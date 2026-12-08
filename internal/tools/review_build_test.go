package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
	"gopkg.in/yaml.v3"
)

func reviewTestProcess(name, status string) platform.Process {
	return platform.Process{ID: "process", ActionName: "stack.build", Status: status,
		ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}, AppVersion: &platform.ProcessAppVersion{ID: "version", Name: name}}
}

// witness: internal/tools/review_build.go | if ops.IsProcessLive(p.Status) && p.ID != "" { → if !ops.IsProcessLive(p.Status) && p.ID != "" {
func TestReviewVersion_RBFlight_Restart_JoinsHead(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"PENDING", "RUNNING"} {
		got := reviewVersionOf("abcdef", "stage", "", nil, []platform.Process{reviewTestProcess("zcp abcdef", status)})
		if got.seen != seenLive || got.id != "version" || got.process != "process" {
			t.Fatalf("%s: got %+v", status, got)
		}
	}
}

// witness: internal/tools/review_build.go | v.ID == active → v.ID != active
// witness: internal/tools/review_build.go | seen = seenInactive → seen = seenActive
func TestReviewVersion_RBActive_ActiveHead_Probes(t *testing.T) {
	t.Parallel()
	other := reviewTestProcess("zcp other", "RUNNING")
	other.AppVersion.ID = "other"
	ended, elsewhere, unnamed, own := other, other, other, other
	ended.Status, unnamed.AppVersion = "FINISHED", nil
	elsewhere.ServiceStacks = []platform.ServiceStackRef{{ID: "web"}}
	own.ActionName, own.AppVersion = "stack.deploy", &platform.ProcessAppVersion{ID: "version", Name: "zcp abcdef"}
	for _, tc := range []struct {
		name    string
		process platform.Process
		want    previewSeen
	}{
		{"its build finished", reviewTestProcess("zcp abcdef", "FINISHED"), seenActive},
		{"its build failed", reviewTestProcess("zcp abcdef", "FAILED"), seenActive},
		{"its own deploy is live", own, seenActive},
		{"another build ended", ended, seenActive},
		{"another stage builds", elsewhere, seenActive},
		{"another build is live", other, seenInactive},
		{"a process without a version is live", unnamed, seenInactive},
	} {
		got := reviewVersionOf("abcdef", "stage", "version", []platform.AppVersionEvent{{ID: "version", Name: "zcp abcdef", Status: "ACTIVE"}}, []platform.Process{tc.process})
		if got.seen != tc.want || got.id != "version" {
			t.Errorf("%s: got %+v, want %d", tc.name, got, tc.want)
		}
	}
}

// witness: internal/tools/review_build.go | if failed { → if !failed {
func TestReviewVersion_RBFailed_EndedHead_ReportsFailure(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"BUILD_FAILED", "DEPLOY_FAILED", "PREPARING_RUNTIME_FAILED", "BUILDING"} {
		got := reviewVersionOf("abcdef", "stage", "", []platform.AppVersionEvent{{ID: "version", Name: "zcp abcdef", Status: status}}, []platform.Process{reviewTestProcess("zcp abcdef", "FAILED")})
		if got.seen != seenFailed || got.id != "version" || got.status != status {
			t.Fatalf("%s: got %+v", status, got)
		}
	}
}

// witness: internal/tools/review_build.go | meta.HQ.Repo != repo → meta.HQ.Repo == repo
func TestReviewStages_RBStages_Repository_CoversParts(t *testing.T) {
	t.Parallel()
	metas := []*workflow.ServiceMeta{
		{HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"}, Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}}},
		{HQ: &workflow.HQRepoRef{AppID: "app", Repo: "other"}, Stages: []topology.StageRef{{Hostname: "otherstage"}}},
	}
	for _, tc := range []struct {
		repo string
		want []topology.StageRef
	}{
		{"code", []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}}},
		{"none", nil},
	} {
		if got := reviewStages(metas, "app", tc.repo); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.repo, got, tc.want)
		}
	}
}

// witness: internal/tools/review_build_take.go | if !slices.ContainsFunc(stages, func(recorded topology.StageRef) bool { return recorded.Hostname == stage.Hostname }) { → if false {
// witness: internal/tools/review_build_take.go | if len(work.build.Parts) == 0 { → if false {
func TestPreviewInventory_RBInventory_RequiresEveryDeclaredStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tier string
		stages     []topology.StageRef
		inherited  bool
		missing    string
	}{
		{name: "the tier has no stages", tier: hqtest.PreviewTierAbsent},
		{name: "stand-up has not written its first record", tier: hqtest.PreviewTierParts, missing: "apistage"},
		{name: "stand-up wrote one of two parts", tier: hqtest.PreviewTierParts, stages: []topology.StageRef{{Hostname: "apistage"}}, missing: "workerstage"},
		{name: "all declared parts", tier: hqtest.PreviewTierParts, stages: []topology.StageRef{{Hostname: "apistage"}, {Hostname: "workerstage"}}},
		{name: "inherited take has no parts", inherited: true, missing: "the taken stage set is missing"},
		{name: "inherited take has its recorded part", inherited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if tc.inherited || req.Method != http.MethodGet || req.URL.Path != "/api/mate/recipe/mate" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return previewTestAnswer(tc.tier), nil
			})
			work := previewWork{app: "app", build: hq.PreviewBuild{Repo: "code", State: hq.PreviewBuildQueued}}
			if tc.inherited {
				work.build = previewTestState(t, hqtest.PreviewBuilding).Mate.PreviewBuilds[0]
				if tc.missing != "" {
					work.build.Parts = nil
				}
				bindings, err := preparePreviewBuild(t.Context(), previewTestDeps(t), client, work)
				if tc.missing != "" {
					if err == nil || !strings.Contains(err.Error(), tc.missing) {
						t.Errorf("inherited stage set: %v, want %s", err, tc.missing)
					}
				} else if err != nil || len(bindings) != 1 || bindings[0].stage != work.build.Parts[0].PreviewStage {
					t.Errorf("inherited stage set: %+v, %v", bindings, err)
				}
				return
			}
			err := reviewResolveSetups(t.Context(), client, work, nil, tc.stages)
			if (err != nil) != (tc.missing != "") || (err != nil && !strings.Contains(err.Error(), tc.missing)) {
				t.Fatalf("stage scope returned %v, missing part %q", err, tc.missing)
			}
			if err == nil && len(tc.stages) == 2 && (tc.stages[0].SetupName != "api" || tc.stages[1].SetupName != "worker") {
				t.Errorf("resolved stage setups: %+v", tc.stages)
			}
		})
	}
}

// witness: internal/tools/review_build.go | if pair.RepoName != repo { → if pair.RepoName == repo {
func TestReviewSetups_RBSetup_Tier_ResolvesOnlyTheRepository(t *testing.T) {
	t.Parallel()
	tier := workflow.MateTier{Pairs: []workflow.MateTierPair{
		{RepoName: "other", Stages: []workflow.MateTierRuntime{{Hostname: "apistage", Setup: "wrong"}}},
		{RepoName: "app", Stages: []workflow.MateTierRuntime{{Hostname: "apistage", Setup: "api"}}},
	}}
	for _, tc := range []struct {
		repo, host, want string
		wantErr          bool
	}{
		{"app", "apistage", "api", false},
		{"app", "missing", "", true},
		{"none", "apistage", "", true},
	} {
		stages := []topology.StageRef{{Hostname: tc.host}}
		err := reviewStageSetups(stages, tier, tc.repo)
		if (err != nil) != tc.wantErr || stages[0].SetupName != tc.want {
			t.Fatalf("%s/%s: got %+v, %v", tc.repo, tc.host, stages, err)
		}
	}
}

// witness: internal/tools/hq_dev_git.go | stateRead = nil → return
func TestMateWatch_RBDevwatch_Ended_ContinuesReading(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "reopened", true: "reopen failed"}[fail], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, next := make(chan struct{}), make(chan struct{}, 1)
				initial := true
				watch := func(context.Context) (<-chan struct{}, error) {
					if initial {
						initial = false
						return first, nil
					}
					if fail {
						return nil, errors.New("watch refused")
					}
					return next, nil
				}
				var said string
				file := mateStateTestFile(t)
				file.name(`"builds":[]`)
				stateRead := make(chan hq.MateRead, 1)
				go shareMateState(ctx, watchMateState(ctx, watch, func(err error) { said = err.Error() }), file.named,
					func() hq.MateRead { return hq.HeardMateRead(hq.MateState{}) }, []chan hq.MateRead{stateRead})
				ticks := make(chan time.Time, 1)
				reads := make(chan string, 4)
				state := "first"
				deps := func(context.Context) (devGitDeps, bool) {
					reads <- state
					return devGitDeps{rt: runtime.Info{ProjectID: state}}, false
				}
				go keepMateDevGit(ctx, deps, time.Time{}, devGitRetryClock{ticks, func(bool) {}}, stateRead, func(string) {})
				synctest.Wait()
				if got := <-reads; got != "first" {
					t.Fatalf("initial state = %q", got)
				}
				state = "after"
				file.name(`"builds":["b1"]`)
				close(first)
				synctest.Wait()
				if fail {
					if said != "watch refused" {
						t.Fatalf("reopen error = %q", said)
					}
					ticks <- time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
					synctest.Wait()
				}
				select {
				case got := <-reads:
					if got != "after" {
						t.Fatalf("read state %q, want after", got)
					}
				default:
					t.Fatal("the observer did not read after the watch ended")
				}
				if !fail {
					state = "next"
					file.name(`"builds":["b1","b2"]`)
					next <- struct{}{}
					synctest.Wait()
					select {
					case got := <-reads:
						if got != "next" {
							t.Fatalf("read state %q, want next", got)
						}
					default:
						t.Fatal("the reopened watch did not deliver the next state")
					}
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}

// witness: internal/tools/hq_dev_git.go | devGitStateChanged(self(), d.stateDir) → devGitStateChanged(hqIdentity(d.rt).ReadMate(), d.stateDir)
func TestMateWatch_RBDevread_OneWakeReadsStateOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := t.TempDir()
		counted := &stateReadCount{hq: hqtest.StateHQ(`{"rev":1,"projectId":"p1","appId":"app-1","repos":[],"changes":[]}`, nil)}
		d := devGitDeps{stateDir: dir, rt: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "p1",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "test-key",
				StatePath: filepath.Join(dir, "hq-state.json"), HTTP: counted}},
			release: func(context.Context, string, string, string, func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseChange{}, nil
			}}
		stateRead := make(chan hq.MateRead, 1)
		stateRead <- hqIdentity(d.rt).ReadMate()
		go keepMateDevGit(ctx, func(context.Context) (devGitDeps, bool) { return d, true }, time.Time{},
			devGitRetryClock{make(chan time.Time), func(bool) {}}, stateRead, func(string) {})
		synctest.Wait()
		handed := hqIdentity(d.rt).ReadMate()
		before := counted.reads()
		stateRead <- handed
		synctest.Wait()
		if got := counted.reads() - before; got != 0 {
			t.Fatalf("a handed read of the Mate's state was followed by %d more reads of HQ, want 0", got)
		}
		cancel()
		synctest.Wait()
	})
}

// witness: internal/tools/mate_state_reads.go | if _, ok := answer.Heard(); ok { → if _, ok := answer.Heard(); !ok {
func TestMateStateShare_RBShare_OneReadPerNamedMoveForBothObservers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		file := mateStateTestFile(t)
		file.name(`"builds":[],"merged":[]`)
		answer := hq.HeardMateRead(hq.MateState{})
		reads := 0
		changed := make(chan struct{})
		devGit, preview := make(chan hq.MateRead, 1), make(chan hq.MateRead, 1)
		go shareMateState(ctx, changed, file.named, func() hq.MateRead { reads++; return answer }, []chan hq.MateRead{devGit, preview})
		for _, step := range []struct {
			name, names string
			down        bool
			reads       int
		}{
			{name: "the service's start", reads: 1},
			{name: "the link came up", names: `"link":"linked","builds":[],"merged":[]`},
			{name: "a Preview build delivered", names: `"link":"linked","builds":["b1"],"merged":[]`, reads: 1},
			{name: "a merge delivered", names: `"link":"linked","builds":["b1"],"merged":["m1"]`, reads: 1},
			{name: "the link went down", names: `"link":"not-linked","reason":"closed","builds":["b1"],"merged":["m1"]`},
			{name: "a build HQ did not answer the read of", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"]`, down: true, reads: 1},
			{name: "the link after an unanswered read", names: `"link":"not-linked","reason":"closed","builds":["b1","b2"],"merged":["m1"]`, reads: 1},
			{name: "the link after it was answered", names: `"link":"linked","builds":["b1","b2"],"merged":["m1"]`},
		} {
			answer = hq.HeardMateRead(hq.MateState{})
			if step.down {
				answer = hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
			}
			before := reads
			if step.names != "" {
				file.name(step.names)
				changed <- struct{}{}
			}
			synctest.Wait()
			if got := reads - before; got != step.reads {
				t.Fatalf("%s: HQ was asked %d times, want %d", step.name, got, step.reads)
			}
			for observer, reader := range map[string]chan hq.MateRead{"dev git": devGit, "Preview": preview} {
				select {
				case <-reader:
					if step.reads == 0 {
						t.Errorf("%s: the %s observer was handed a read", step.name, observer)
					}
				default:
					if step.reads == 1 {
						t.Errorf("%s: the %s observer was not handed the read", step.name, observer)
					}
				}
			}
		}
	})
}

// mateStateFile is the Mate's state file its server replaces.
type mateStateFile struct {
	t    *testing.T
	path string
}

func mateStateTestFile(t *testing.T) mateStateFile {
	t.Helper()
	return mateStateFile{t: t, path: filepath.Join(t.TempDir(), "state.json")}
}

// name replaces the file with one naming fields, which hold the link's
// standing unless they name it.
func (f mateStateFile) name(fields string) {
	f.t.Helper()
	if !strings.Contains(fields, `"link"`) {
		fields = `"link":"linked",` + fields
	}
	if !strings.Contains(fields, `"merged"`) {
		fields += `,"merged":[]`
	}
	if err := os.WriteFile(f.path, []byte("{"+fields+"}"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f mateStateFile) named() hq.MateStateNamed {
	return hq.NewHQMateStateSource(nil, hq.Identity{}, f.path).Named()
}

// stateReadCount is an HQ that counts the Mate's state reads it answers.
type stateReadCount struct {
	hq hq.Doer
	mu sync.Mutex
	n  int
}

func (c *stateReadCount) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/mate/state" {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
	return c.hq.Do(req)
}

func (c *stateReadCount) reads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// witness: internal/tools/hq_change_description.go | ExpectedHead: head → ExpectedHead: ""
func TestDescriptionEdit_RBDescribeHead_BindsWordsToCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, head, body, title string
	}{
		{"first commit", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "first description", "First"},
		{"different commit", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "second description", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := descriptionEdit(tc.body, tc.title, tc.head)
			if got.ExpectedHead != tc.head || got.Body == nil || *got.Body != tc.body || (tc.title == "" && got.Title != nil) || (tc.title != "" && (got.Title == nil || *got.Title != tc.title)) {
				t.Fatalf("description edit = %+v, want body, title and expected head for %s", got, tc.head)
			}
		})
	}
}

// witness: internal/ops/review_readiness.go | if !public { → if public {
func TestReviewSetup_RBWorker_PreservesDeclaredReadiness(t *testing.T) {
	t.Parallel()
	body := "zerops:\n  - setup: worker\n    run:\n      start: worker\n    deploy:\n      temporaryShutdown: true\n      readinessCheck:\n        exec:\n          command: check-worker\n"
	got, path, err := ops.ReviewStageSetup(body, "worker", 0, false, false)
	if err != nil || path != "" {
		t.Fatalf("worker setup: path %q, error %v", path, err)
	}
	var doc struct {
		Zerops []struct {
			Deploy struct {
				TemporaryShutdown bool           `yaml:"temporaryShutdown"`
				ReadinessCheck    map[string]any `yaml:"readinessCheck"`
			} `yaml:"deploy"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	check := doc.Zerops[0].Deploy.ReadinessCheck
	exec, _ := check["exec"].(map[string]any)
	if doc.Zerops[0].Deploy.TemporaryShutdown || exec["command"] != "check-worker" || check["httpGet"] != nil {
		t.Fatalf("worker deploy: %+v", doc.Zerops[0].Deploy)
	}
}

// witness: internal/ops/review_readiness.go | check["httpGet"] = map[string]any{"path": path, "port": port} → check["httpGet"] = map[string]any{"path": "/", "port": port}
func TestReviewSetup_RBReadiness_PublicStage_UsesProbePath(t *testing.T) {
	t.Parallel()
	body := "zerops:\n  - setup: base\n    run:\n      healthCheck:\n        httpGet:\n          path: /ready\n  - setup: web\n    extends: base\n    deploy:\n      temporaryShutdown: true\n"
	body = strings.Replace(body, "path: /ready", "path: /ready\n          port: 3000", 1)
	got, path, err := ops.ReviewStageSetup(body, "web", 80, true, true)
	if err != nil || path != "/ready" {
		t.Fatalf("public setup: path %q, error %v", path, err)
	}
	var doc struct {
		Zerops []struct {
			Deploy struct {
				TemporaryShutdown bool `yaml:"temporaryShutdown"`
				ReadinessCheck    struct {
					HTTPGet struct {
						Path string `yaml:"path"`
						Port int    `yaml:"port"`
					} `yaml:"httpGet"`
				} `yaml:"readinessCheck"`
			} `yaml:"deploy"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	check := doc.Zerops[1].Deploy.ReadinessCheck.HTTPGet
	if doc.Zerops[1].Deploy.TemporaryShutdown || check.Path != path || check.Port != 3000 {
		t.Fatalf("public deploy: %+v", doc.Zerops[1].Deploy)
	}
}

// witness: internal/tools/review_build_run.go | s.public || listens → s.public
// witness: internal/ops/review_readiness.go | if dynamic { → if false {
// witness: internal/tools/review_build_run.go | port, hasPort := ops.PreferredHTTPPort(read.svc.Ports) → port, _ := ops.PreferredHTTPPort(read.svc.Ports); hasPort := false
func TestReviewStage_RBListener_PooledListenerNeedsCandidatePort(t *testing.T) {
	t.Parallel()
	const (
		noPort   = "zerops:\n  - setup: app\n    run:\n      start: zsc noop --silent\n"
		withPort = "zerops:\n  - setup: app\n    run:\n      start: node server.js\n      ports:\n        - port: 3000\n          httpSupport: true\n"
		static   = "zerops:\n  - setup: app\n    build:\n      deployFiles: ./\n    run:\n      base: static@1\n"
		listener = `{"version":1,"servers":[{"name":"apppool-1","port":3000,"command":"node server.js","service":"apppool"}]}`
		worker   = `{"version":1,"servers":[{"name":"worker","command":"node worker.js","service":"apppool"}]}`
	)
	metas := []*workflow.ServiceMeta{{
		Hostname: "apppool", DevPool: &workflow.DevPoolRef{},
		HQ:     &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}},
	}}
	pool := reviewPoolForStage(metas, "app", "code", "appstage")
	if pool != "apppool" {
		t.Fatalf("stage pool = %q, want apppool", pool)
	}
	for _, row := range []struct {
		name, yaml, declaration    string
		dynamic, public, wantBuild bool
	}{
		{name: "listening dynamic part without a stage port", yaml: noPort, declaration: listener, dynamic: true},
		{name: "dynamic worker without a listener", yaml: noPort, declaration: worker, dynamic: true, wantBuild: true},
		{name: "dynamic candidate adds the stage port", yaml: withPort, declaration: listener, dynamic: true, wantBuild: true},
		{name: "public static stage uses its platform port", yaml: static, declaration: `{"version":1}`, public: true, wantBuild: true},
	} {
		d := previewTestDeps(t)
		mock := d.client.(*platform.Mock).
			WithServices([]platform.ServiceStack{{
				ID: "stage", Name: "appstage", ProjectID: "project", Status: "ACTIVE",
				Ports:                []platform.Port{{Port: 80, Scheme: "http"}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
			}}).
			WithError("BuildAndDeployAppVersion", errors.New("stop after opening the candidate source"))
		client := &previewSubmission{Client: mock}
		d.client = client
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req, "build-1")
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		source := reviewTestSource{yaml: row.yaml, devServers: row.declaration}
		run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: source,
			repository: "app/code", candidate: "candidate", report: &report}
		binding := previewBinding{stage: hq.PreviewStage{Part: "appstage", Setup: "app", Stage: "appstage"},
			id: "stage", pool: pool, dynamic: row.dynamic, public: row.public}
		part, _, err := previewTestPass(t, &run, binding, partUnread)
		if err != nil {
			t.Fatalf("%s: %v", row.name, err)
		}
		if row.wantBuild {
			if client.creates != 1 || part.Outcome == reviewOutcomeFailed {
				t.Errorf("%s: candidate creations %d, part %+v; want one private/candidate-port build", row.name, client.creates, part)
			}
			continue
		}
		if client.creates != 0 || part.Outcome != reviewOutcomeFailed || part.Phase != reviewPhaseBuild {
			t.Errorf("%s: candidate creations %d, part %+v; want a build refusal", row.name, client.creates, part)
		}
		for _, want := range []string{"apppool-1", "3000", "setup app", "run.ports", "real start"} {
			if !strings.Contains(part.Reason, want) {
				t.Errorf("%s: reason %q lacks %q", row.name, part.Reason, want)
			}
		}
	}

	rewritten, _, err := ops.ReviewStageSetup(withPort, "app", 80, true, true)
	if err != nil {
		t.Fatalf("candidate port: %v", err)
	}
	if readiness := ops.ReviewReadinessOf(rewritten, "app"); readiness.Port != 3000 {
		t.Errorf("candidate readiness = %+v, want its own port 3000", readiness)
	}
}

// previewStateFixture is HQ's answer to the Mate's state read; while Down,
// HQ does not answer it.
type previewStateFixture struct {
	Mate *hq.MateState `json:"mate"`
	Down bool          `json:"-"`
}

func (s *previewStateFixture) read() hq.MateRead {
	if s.Down {
		return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	}
	return hq.HeardMateRead(*s.Mate)
}

func previewTestState(t *testing.T, builds string) previewStateFixture {
	t.Helper()
	var state previewStateFixture
	if err := json.Unmarshal([]byte(hqtest.PreviewState(builds)), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func previewTestHQ(t *testing.T, doer checkLogDoer) hq.Client {
	t.Helper()
	hqc, err := hq.Open(doer, hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	return hqc
}

func previewTestAnswer(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func previewTestRefusal(status int, body string) *http.Response {
	response := previewTestAnswer(body)
	response.StatusCode = status
	return response
}

func previewTestBinding() previewBinding {
	return previewBinding{stage: hq.PreviewStage{Part: "apistage", Setup: "api", Stage: "apistage"}, id: "stage"}
}

func previewTestDeps(t *testing.T) devGitDeps {
	t.Helper()
	service := platform.ServiceStack{ID: "stage", Name: "apistage", ProjectID: "project", Status: "ACTIVE", Ports: []platform.Port{{Port: 80, Scheme: "http"}},
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	client := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{service})
	return devGitDeps{client: client, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project", OrgID: "org",
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
}

func previewTestWork(state previewStateFixture, build hq.PreviewBuild) *previewWork {
	return &previewWork{app: *state.Mate.AppID, build: build, read: state.read}
}

// witness: internal/tools/review_build.go | build.ID == "" → build.ID == "no-id"
func TestPreviewAdmission_RBAdmission_QueueStartsTheExactBuild(t *testing.T) {
	t.Parallel()
	queued := previewTestState(t, hqtest.PreviewQueued).Mate.PreviewBuilds[0]
	building := previewTestState(t, hqtest.PreviewBuilding).Mate.PreviewBuilds[0]
	for _, tc := range []struct {
		name  string
		build hq.PreviewBuild
		want  previewAction
	}{
		{"described change alone", hq.PreviewBuild{Repo: "code", Head: queued.Head, Origin: "accept", State: "queued"}, previewIgnore},
		{"queued Accept", queued, previewTake},
		{"queued Rebuild", hq.PreviewBuild{ID: queued.ID, Repo: queued.Repo, Head: queued.Head, Origin: "rebuild", State: "queued"}, previewTake},
		{"work origin", hq.PreviewBuild{ID: queued.ID, Repo: queued.Repo, Head: queued.Head, Origin: "work", State: "queued"}, previewIgnore},
		{"existing take", building, previewResume},
		{"stopped", hq.PreviewBuild{ID: queued.ID, Repo: queued.Repo, Head: queued.Head, Origin: "accept", State: "stopped"}, previewIgnore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := previewAdmission(tc.build); got != tc.want {
				t.Errorf("action = %v, want %v", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | take := hq.PreviewBuildTake{Head: build.Head, Stages: stages} → take := hq.PreviewBuildTake{Head: build.Main, Stages: stages}
func TestPreviewTake_RBEmpty_StageLessAcceptCarriesSnapshot(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"accept", "rebuild"} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			state := previewTestState(t, strings.Replace(hqtest.PreviewQueued, "accept", origin, 1))
			build := state.Mate.PreviewBuilds[0]
			// The change's mutable head is deliberately different from the queued head.
			other := "newer-draft"
			state.Mate.Changes[0].Head = &other
			var calls int
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				calls++
				var take hq.PreviewBuildTake
				if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
					return nil, err
				}
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/preview-builds/build-1/take" || take.Head != hqtest.PreviewHead || take.Main != hqtest.PreviewMain || take.Stages == nil || len(take.Stages) > 0 || take.Snapshot == nil || take.Snapshot.VaultDigest == "" {
					t.Errorf("Take = %s %s %+v", req.Method, req.URL.Path, take)
				}
				return previewTestAnswer(hqtest.PreviewTakenEmpty), nil
			})
			d := previewTestDeps(t)
			err := executePreviewBuild(t.Context(), d, client, previewTestWork(state, build), nil)
			if err != nil || calls != 1 {
				t.Fatalf("empty Take made %d calls: %v", calls, err)
			}
		})
	}
}

// witness: internal/tools/review_build_take.go | current.Head == take.Head → current.Head != take.Head
func TestPreviewTake_RBReceipt_AnUnansweredTakeUsesHQsState(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{"lost answer", "gateway error", "HQ refused"} {
		t.Run(reply, func(t *testing.T) {
			t.Parallel()
			state := previewTestState(t, hqtest.PreviewQueued)
			build := state.Mate.PreviewBuilds[0]
			take := hq.PreviewBuildTake{Head: build.Head, Main: hqtest.PreviewMain, Stages: []hq.PreviewStage{previewTestBinding().stage}}
			calls := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/api/mate/preview-builds/build-1/take" {
					t.Errorf("unexpected request %s", req.URL.Path)
				}
				if reply == "HQ refused" {
					refused := previewTestAnswer(hqtest.PreviewEnded)
					refused.StatusCode = http.StatusConflict
					return refused, nil
				}
				state = previewTestState(t, hqtest.PreviewBuilding)
				if reply == "gateway error" {
					lost := previewTestAnswer(`{}`)
					lost.StatusCode = http.StatusBadGateway
					return lost, nil
				}
				return nil, errors.New("lost response")
			})
			ended := make(chan struct{})
			close(ended)
			work := previewTestWork(state, build)
			work.read = state.read
			work.changed = ended
			receipt, err := previewTakeReceipt(ctx, client, work, &take)
			if calls != 1 || (err != nil) != (reply == "HQ refused") {
				t.Fatalf("Take calls %d, receipt %+v, error %v", calls, receipt, err)
			}
			if err == nil && (receipt.BuildID != build.ID || receipt.TakeID != "take-1" || receipt.State != hq.PreviewBuildBuilding) {
				t.Fatalf("take receipt = %+v", receipt)
			}
		})
	}
}

// witness: internal/tools/review_build_take.go | refused.Reason == "main_moved" → refused.Reason == "build_taken"
func TestPreviewTake_RBTakeRetry_PreWriteFailureRetriesWithCurrentMain(t *testing.T) {
	t.Parallel()
	const newMain = "cccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct {
		name, body, nextMain string
		status, failedWrites int
		transport            error
		wantErr              bool
	}{
		{name: "HQ unavailable", status: 503, body: hqtest.PreviewHQBusy, failedWrites: 1},
		{name: "connection refused", transport: syscall.ECONNREFUSED, failedWrites: 1},
		{name: "main moved", status: 409, body: hqtest.PreviewMainMoved, nextMain: newMain, failedWrites: 1},
		{name: "already taken", status: 409, body: hqtest.PreviewAlreadyTaken, failedWrites: 1, wantErr: true},
		{name: "HQ remains unavailable", status: 503, body: hqtest.PreviewHQBusy, failedWrites: 4, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				state := previewTestState(t, hqtest.PreviewQueued)
				build := state.Mate.PreviewBuilds[0]
				work := previewTestWork(state, build)
				var mains []string
				client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					var take hq.PreviewBuildTake
					if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
						return nil, err
					}
					if req.URL.Path != "/api/mate/preview-builds/build-1/take" || take.Head != build.Head {
						t.Errorf("request changed build identity: %s, %+v", req.URL.Path, take)
					}
					mains = append(mains, take.Main)
					if len(mains) > tc.failedWrites {
						return previewTestAnswer(hqtest.PreviewTaken), nil
					}
					if tc.nextMain != "" {
						state.Mate.Repos[0].MainHead = &tc.nextMain
					}
					if tc.transport != nil {
						return nil, tc.transport
					}
					return previewTestRefusal(tc.status, tc.body), nil
				})
				start := time.Now()
				var waits []time.Duration
				work.waits.retryAt = func(_ context.Context, at time.Time) error {
					waits = append(waits, at.Sub(start))
					return nil
				}
				take := hq.PreviewBuildTake{Head: build.Head, Stages: []hq.PreviewStage{previewTestBinding().stage}}
				receipt, err := previewTakeReceipt(t.Context(), client, work, &take)
				if (err != nil) != tc.wantErr || !tc.wantErr && receipt.TakeID != "take-1" {
					t.Fatalf("Take = %+v, %v", receipt, err)
				}
				wantWaits := []time.Duration{time.Minute}
				switch tc.body {
				case hqtest.PreviewAlreadyTaken:
					wantWaits = nil
				case hqtest.PreviewHQBusy:
					if tc.wantErr {
						wantWaits = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
						if !errors.Is(err, errPreviewRetriesSpent) {
							t.Fatalf("exhausted Take = %v, want unavailable", err)
						}
					}
				}
				if !slices.Equal(waits, wantWaits) || len(mains) != len(wantWaits)+1 {
					t.Fatalf("retry times %v, take mains %v, want times %v", waits, mains, wantWaits)
				}
				for i, main := range mains {
					want := hqtest.PreviewMain
					if i > 0 && tc.nextMain != "" {
						want = tc.nextMain
					}
					if main != want {
						t.Errorf("Take %d main = %s, want %s", i, main, want)
					}
				}
			})
		})
	}
}

// witness: internal/tools/review_build.go | previewPhaseOrder(step.Phase) != previewPhaseOrder(previous.Phase)+1 → previewPhaseOrder(step.Phase) == previewPhaseOrder(previous.Phase)+1
func TestPreviewReport_RBProgress_OnlyLaterStepsAdvance(t *testing.T) {
	t.Parallel()
	last := hq.PreviewBuildProgress{TakeID: "take-1"}
	for _, tc := range []struct {
		part, phase, state string
		sequence           int
	}{
		{"api", "build", "started", 1},
		{"api", "build", "started", 0},
		{"api", "deploy", "started", 0},
		{"api", "build", "passed", 2},
		{"api", "health", "started", 0},
		{"api", "deploy", "started", 3},
		{"api", "build", "passed", 0},
		{"api", "deploy", "passed", 4},
		{"api", "build", "started", 0},
		{"api", "health", "started", 5},
		{"web", "health", "started", 6},
		{"api", "health", "passed", 7},
		{"api", "health", "failed", 0},
		{"web", "health", "failed", 8},
	} {
		step := hq.PreviewBuildStep{Part: tc.part, Phase: tc.phase, State: tc.state}
		next, state := previewNextReport(last, previewObservation{step: step})
		if state != hq.PreviewBuildBuilding || (next == nil) != (tc.sequence == 0) {
			t.Fatalf("step %+v after %+v gave %+v, %s", step, last, next, state)
		}
		if next != nil {
			if next.Sequence != tc.sequence || next.Wait != "" || !slices.Contains(next.Steps, step) || next.TakeID != last.TakeID {
				t.Fatalf("step %+v gave %+v, want sequence %d", step, next, tc.sequence)
			}
			last = *next
		}
	}
	if len(last.Steps) != 4 || slices.ContainsFunc(last.Steps, func(s hq.PreviewBuildStep) bool { return s.State == "started" }) {
		t.Errorf("terminal steps = %+v", last.Steps)
	}
}

// witness: internal/tools/review_build.go | next.Wait, next.Reason = previewStageWait, observed.waitReason → next.Wait, next.Reason = previewStageWait, previewStageLocked
func TestReviewRetry_RBRetry_Unavailable_IsBounded(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, reason := range []string{"stage_lock", "stage_unavailable"} {
		last := hq.PreviewBuildProgress{TakeID: "take-1", Steps: []hq.PreviewBuildStep{{Part: "api", Phase: "build", State: "started"}}}
		for tries, retryAt := range []string{"2026-11-28T12:01:00Z", "2026-11-28T12:05:00Z", "2026-11-28T12:15:00Z", ""} {
			next, outcome := previewNextReport(last, previewObservation{waitReason: reason, tries: tries, now: at})
			switch {
			case reason == "stage_lock":
				if next == nil || next.Wait != "stage" || next.Reason != reason || next.RetryAt != "" {
					t.Errorf("a held stage after %d tries = %+v %s, want a wait with no time", tries, next, outcome)
				}
			case retryAt == "":
				if next != nil || outcome != "unavailable" {
					t.Errorf("%s after %d tries = %+v %s, want unavailable", reason, tries, next, outcome)
				}
			case next == nil || next.Wait != "stage" || next.Reason != reason || next.RetryAt != retryAt || next.Sequence != tries+1 || outcome != hq.PreviewBuildBuilding || !slices.Equal(next.Steps, last.Steps):
				t.Fatalf("%s after %d tries = %+v %s, want retry at %s", reason, tries, next, outcome, retryAt)
			default:
				last = *next
			}
		}
	}
}

// witness: internal/tools/review_build.go | case reviewOutcomeFailed: → case "invalid-failure":
func TestPreviewOutcome_RBOutcome_AnUnhealthyPartFailsTheBuild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ api, worker, outcome string }{
		{"ok", "ok", "passed"},
		{"failed", "ok", "failed"},
		{"ok", "failed", "failed"},
		{"unavailable", "failed", "failed"},
		{"ok", "unavailable", "unavailable"},
		{"not_run", "ok", "unavailable"},
	} {
		parts := []hq.PreviewBuildPart{
			{PreviewStage: hq.PreviewStage{Part: "api"}, Outcome: tc.api, Phase: "health"},
			{PreviewStage: hq.PreviewStage{Part: "worker"}, Outcome: tc.worker, Phase: "health"},
		}
		if got := previewOutcome(parts); string(got) != tc.outcome {
			t.Errorf("%+v = %s, want %s", parts, got, tc.outcome)
		}
	}
}

// witness: internal/tools/review_build_take.go | scope: d.rt.ProjectID, id: row.ID → scope: d.rt.ProjectID, id: row.Key
func TestPreviewSnapshot_RBSnapshot_FinishCarriesOnlyAnOpaqueVaultDigest(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	revision := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	mock := d.client.(*platform.Mock)
	for _, tc := range []struct {
		key, value    string
		at            time.Time
		changesDigest bool
	}{
		{"sample_name", "sample_value", revision, false},
		{"another_name", "another_value", revision, false},
		{"sample_name", "sample_value", revision.Add(time.Second), true},
	} {
		mock.WithProjectEnv([]platform.ProjectEnvVar{{ID: "row-1", Key: tc.key, Content: tc.value, LastUpdate: tc.at}})
		snapshot, err := readPreviewSnapshot(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		expected := previewSnapshot([]hq.PreviewBuildService{{Name: "apistage", Type: "nodejs", Version: "22"}}, []previewVaultRevision{{scope: "project", id: "row-1", at: revision}})
		body, err := json.Marshal(hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead, Outcome: "passed", Snapshot: snapshot})
		if err != nil {
			t.Fatal(err)
		}
		if (snapshot.VaultDigest != expected.VaultDigest) != tc.changesDigest || len(snapshot.VaultDigest) != 64 || !slices.Equal(snapshot.Services, expected.Services) || strings.Contains(string(body), tc.key) || strings.Contains(string(body), tc.value) {
			t.Errorf("wrong environment snapshot: %+v", snapshot)
		}
	}
}

// witness: internal/tools/review_build_take.go | buildID + "\x00" + main → main + "\x00" + main
// witness: internal/tools/review_build_take.go | []byte(main + "\x00" + head) → []byte(head + "\x00" + head)
func TestReviewCandidate_RBCandidate_MainAndHead_IdentifyTheSource(t *testing.T) {
	t.Parallel()
	for _, origin := range []hq.PreviewBuildOrigin{hq.PreviewBuildAccept, hq.PreviewBuildRebuild, hq.PreviewBuildWork} {
		a := previewCandidateName(origin, "build-1", "main-one", "feature")
		for _, tc := range []struct {
			id, main, head string
			same, source   bool
		}{
			{"build-1", "main-one", "feature", true, true},
			{"build-1", "main-two", "feature", false, false},
			{"build-1", "main-one", "another", false, false},
			{"build-2", "main-one", "feature", false, true},
		} {
			got := previewCandidateName(origin, tc.id, tc.main, tc.head)
			if (got == a) != tc.same || len(got) > 40 || topology.AppVersionCommit(ops.AppVersionName(got)) != "" {
				t.Errorf("%s candidate for %+v = %s", origin, tc, got)
			}
			if strings.HasPrefix(got, previewWorkSource("main-one", "feature")) != (tc.source && origin == hq.PreviewBuildWork) {
				t.Errorf("%s candidate %s for %+v, want a work build of the same main and head to show it", origin, got, tc)
			}
		}
	}
}

// previewBuiltStages serves the stages' active versions and makes every
// submitted candidate the active one.
type previewBuiltStages struct {
	*platform.Mock
	services  []platform.ServiceStack
	candidate string
	processes []platform.Process
}

func (s *previewBuiltStages) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	for i := range s.services {
		svc := &s.services[i]
		if id != "av-"+svc.ID+"-"+ops.AppVersionName(s.candidate) {
			continue
		}
		svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: id}
		process := reviewTestProcess(ops.AppVersionName(s.candidate), platform.ProcessStatusFinished)
		process.ID, process.AppVersion.ID, process.ServiceStacks = "build-"+svc.ID, id, []platform.ServiceStackRef{{ID: svc.ID}}
		s.processes = append(s.processes, process)
		s.WithServices(s.services).WithProcess(&process).WithProjectProcesses(s.processes).
			WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusActive}})
		return &process, nil
	}
	return nil, fmt.Errorf("unexpected submission of %s", id)
}

// witness: internal/tools/review_build.go | case read.found.built == "": → case read.found.built != "":
func TestPreviewBuild_RBBuilt_AcceptOfARunningSource_IsOnlyChecked(t *testing.T) {
	t.Parallel()
	const other = "dddddddddddddddddddddddddddddddddddddddd"
	candidate := func(origin hq.PreviewBuildOrigin, id, main, head string) string {
		return ops.AppVersionName(previewCandidateName(origin, id, main, head))
	}
	work := candidate(hq.PreviewBuildWork, "work-1", hqtest.PreviewMain, hqtest.PreviewHead)
	buildStarted := []hq.PreviewBuildStep{{Part: "api", Phase: "build", State: "started"}}
	for _, tc := range []struct {
		name     string
		origin   hq.PreviewBuildOrigin
		api, web string // the name of the stage's active version
		versions []platform.AppVersionEvent
		process  string // the name behind a running build of web
		recorded []hq.PreviewBuildStep
		stopped  bool
		checked  bool
		want     hq.PreviewBuildState
	}{
		{name: "Accept of the running work build", origin: "accept", api: work, web: work, checked: true, want: "passed"},
		{name: "main moved", origin: "accept", api: candidate("work", "work-1", other, hqtest.PreviewHead), web: candidate("work", "work-1", other, hqtest.PreviewHead), want: "passed"},
		{name: "another head", origin: "accept", api: candidate("work", "work-1", hqtest.PreviewMain, other), web: candidate("work", "work-1", hqtest.PreviewMain, other), want: "passed"},
		{name: "one of two stages differs", origin: "accept", api: work, web: candidate("work", "work-1", hqtest.PreviewMain, other), want: "passed"},
		{name: "the work candidate failed", origin: "accept", api: work, web: "zcp older",
			versions: []platform.AppVersionEvent{{ID: "web-failed", Name: work, ServiceStackID: "web-id", Status: platform.BuildStatusBuildFailed}}, want: "passed"},
		{name: "a work build is in flight", origin: "accept", api: work, web: work, process: candidate("work", "work-2", hqtest.PreviewMain, hqtest.PreviewHead), want: "passed"},
		{name: "Rebuild of the running source", origin: "rebuild", api: work, web: work, want: "passed"},
		{name: "second work build", origin: "work", api: work, web: work, want: "passed"},
		{name: "Accept after a failed Accept", origin: "accept", api: candidate("accept", "accept-1", hqtest.PreviewMain, hqtest.PreviewHead), web: candidate("accept", "accept-1", hqtest.PreviewMain, hqtest.PreviewHead), want: "passed"},
		{name: "a resumed take had begun to build", origin: "accept", api: work, web: work, recorded: buildStarted, want: "passed"},
		{name: "a resumed check of a stage that moved on", origin: "accept", api: work, web: "zcp older",
			recorded: []hq.PreviewBuildStep{{Part: "api", Phase: "health", State: "started"}}, checked: true, want: "unavailable"},
		{name: "the running work build is unhealthy", origin: "accept", api: work, web: work, stopped: true, checked: true, want: "failed"},
		{name: "a stage could not be read", origin: "accept", api: work, web: work,
			versions: []platform.AppVersionEvent{{ID: "web-nameless", ServiceStackID: "web-id", Status: "BACKUP"}}, checked: true, want: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				mock := d.client.(*platform.Mock)
				work := previewWork{app: "app", build: hq.PreviewBuild{ID: "build-1", Repo: "code", Head: hqtest.PreviewHead, Origin: tc.origin}}
				bindings := make([]previewBinding, 0, 2)
				stages := &previewBuiltStages{Mock: mock, candidate: previewCandidateName(tc.origin, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)}
				names := slices.Clone(tc.versions)
				for _, part := range []struct{ name, active string }{{"api", tc.api}, {"web", tc.web}} {
					id := part.name + "-id"
					service := platform.ServiceStack{ID: id, Name: part.name, ProjectID: "project", Status: "ACTIVE",
						ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: part.name + "-active"}}
					if tc.stopped {
						service.Status = platform.ServiceStatusStopped
					}
					stages.services = append(stages.services, service)
					bindings = append(bindings, previewBinding{stage: hq.PreviewStage{Part: part.name, Setup: part.name, Stage: part.name}, id: id})
					active := platform.AppVersionEvent{ID: part.name + "-active", Name: part.active, ServiceStackID: id, Status: platform.AppVersionStatusActive}
					names = append(names, active)
					listed := []platform.AppVersionEvent{{ID: active.ID, Status: active.Status}}
					for _, v := range tc.versions {
						if v.ServiceStackID == id {
							listed = append(listed, platform.AppVersionEvent{ID: v.ID, Status: v.Status})
						}
					}
					mock.WithServiceAppVersions(id, listed)
				}
				named := slices.DeleteFunc(names, func(v platform.AppVersionEvent) bool { return v.Name == "" })
				mock.WithServices(stages.services).WithAppVersionEvents(named)
				if tc.process != "" {
					running := reviewTestProcess(tc.process, platform.ProcessStatusRunning)
					running.ID, running.AppVersion.ID, running.ServiceStacks = "in-flight", "web-in-flight", []platform.ServiceStackRef{{ID: "web-id"}}
					finished := running
					finished.Status = platform.ProcessStatusFinished
					mock.WithProjectProcesses([]platform.Process{running}).WithProcess(&finished)
				}
				d.client = stages

				var steps []hq.PreviewBuildStep
				var finish hq.PreviewBuildFinish
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/progress":
						progress, reply := previewAnswerProgress(t, req, "build-1")
						steps = progress.Steps
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
							return nil, fmt.Errorf("decode Preview finish: %w", err)
						}
						answer := map[hq.PreviewBuildState]string{"passed": hqtest.PreviewFinished, "failed": hqtest.PreviewFailed, "unavailable": hqtest.PreviewUnavailable}
						return previewTestAnswer(answer[finish.Outcome]), nil
					default:
						return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
					}
				})
				report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{},
					last: hq.PreviewBuildProgress{TakeID: "take-1", Steps: slices.Clone(tc.recorded)}}
				result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead}
				for _, binding := range bindings {
					result.Parts = append(result.Parts, hq.PreviewBuildPart{PreviewStage: binding.stage, Outcome: previewNotRun})
				}
				run := previewRunOf(d, &work, hqtest.PreviewMain, reviewTestSource{yaml: "zerops: [{setup: api}, {setup: web}]"}, &report)
				runErr := run.run(t.Context(), bindings, &result)
				if _, err := report.complete(t.Context(), result, runErr); err != nil {
					t.Fatal(err)
				}

				if finish.Outcome != tc.want || len(finish.Parts) != 2 {
					t.Fatalf("finished as %+v, want %s", finish, tc.want)
				}
				for i, svc := range stages.services {
					running := svc.ActiveAppVersion.ID
					if (running == svc.Name+"-active") != tc.checked {
						t.Errorf("%s runs %s, want only checked %t", svc.Name, running, tc.checked)
					}
					if tc.want != hq.PreviewBuildUnavailable && finish.Parts[i].AppVersionID != running {
						t.Errorf("%s finished with version %q, the stage runs %s", svc.Name, finish.Parts[i].AppVersionID, running)
					}
				}
				if tc.checked && slices.ContainsFunc(steps, func(s hq.PreviewBuildStep) bool { return s.Phase != "health" }) {
					t.Errorf("steps = %+v, want health only", steps)
				}
				if tc.want == hq.PreviewBuildPassed && (finish.BuiltTree != reviewTestTree || finish.Snapshot == nil) {
					t.Errorf("passed without the built tree or the snapshot: %+v", finish)
				}
				if !tc.checked && !slices.ContainsFunc(steps, func(s hq.PreviewBuildStep) bool { return s.Phase == "build" }) {
					t.Errorf("steps = %+v, want a build", steps)
				}
				if tc.stopped && (finish.Parts[0].Outcome != "failed" || finish.Parts[0].Phase != "health") {
					t.Errorf("unhealthy part = %+v, want a failed health check", finish.Parts[0])
				}
				t.Logf("%s finished %s with versions %v", tc.name, finish.Outcome, []string{finish.Parts[0].AppVersionID, finish.Parts[1].AppVersionID})
			})
		})
	}
}

// previewTestPass runs one pass of one part that starts in state.
func previewTestPass(t *testing.T, run *previewStageRun, binding previewBinding, state previewPartState) (hq.PreviewBuildPart, previewPartState, error) {
	t.Helper()
	parts := []previewPart{{binding: binding, state: state, result: &hq.PreviewBuildPart{PreviewStage: binding.stage}}}
	err := run.pass(t.Context(), parts)
	return *parts[0].result, parts[0].state, err
}

// witness: internal/tools/review_build.go | (state == partUnread || state == partToSubmit): → state != partPassed:
func TestPreviewPart_RBPart_ChangesOnlyByItsRows(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		states []previewPartState
		seen   previewSeen
		next   previewPartState
	}{
		{[]previewPartState{partUnread}, seenNothing, partUnread},
		{[]previewPartState{partUnread}, seenInactive, partUnread},
		{[]previewPartState{partSubmitted, partBuilding}, seenNothing, partSubmitted},
		{[]previewPartState{partSubmitted, partBuilding}, seenInactive, partSubmitted},
		{[]previewPartState{partUnread}, seenAbsent, partToSubmit},
		{[]previewPartState{partSubmitted}, seenAbsent, partSubmitted},
		{[]previewPartState{partUnread, partSubmitted}, seenLive, partBuilding},
		{[]previewPartState{partUnread, partSubmitted, partBuilding}, seenActive, partProbing},
		{[]previewPartState{partUnread, partSubmitted, partBuilding}, seenFailed, partFailed},
		{[]previewPartState{partToSubmit}, submitAccepted, partBuilding},
		{[]previewPartState{partToSubmit}, submitLost, partSubmitted},
		{[]previewPartState{partToSubmit}, submitRefused, partFailed},
		{[]previewPartState{partToSubmit}, submitUnasked, partUnread},
		{[]previewPartState{partProbing}, probeHealthy, partPassed},
		{[]previewPartState{partProbing}, probeUnhealthy, partFailed},
		{[]previewPartState{partProbing}, probeUnverified, partSubmitted},
		{[]previewPartState{partUnread, partToSubmit}, seenGivenUp, partUnread},
		{[]previewPartState{partSubmitted, partBuilding, partProbing, partPassed}, seenGivenUp, partSubmitted},
		{[]previewPartState{partFailed}, seenGivenUp, partFailed},
	} {
		for _, state := range row.states {
			if next := nextPart(state, row.seen); next != row.next {
				t.Errorf("state %d seeing %d = %d, want %d", state, row.seen, next, row.next)
			}
		}
	}
}

// witness: internal/tools/review_build_run.go | if err := r.advance(ctx, part, seen); err != nil { → if err := r.advance(ctx, part, seen); err != nil || r.follow(ctx, parts[i:i+1]) != nil {
func TestPreviewPass_RBSubmitSet_ReadyPartsBuildTogether(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const candidate = "candidate"
		d := previewTestDeps(t)
		stages := &previewHeldBuilds{Mock: d.client.(*platform.Mock), ended: make(map[string]chan struct{})}
		d.client = stages
		names := []string{"api", "web", "worker"}
		parts := make([]previewPart, len(names))
		services := make([]platform.ServiceStack, len(names))
		versions := make([]platform.AppVersionEvent, len(names))
		for i, name := range names {
			stage := hq.PreviewStage{Part: name, Setup: name, Stage: name}
			parts[i] = previewPart{binding: previewBinding{id: name, stage: stage}, result: &hq.PreviewBuildPart{PreviewStage: stage}}
			services[i] = platform.ServiceStack{ID: name, Name: name, ProjectID: "project", Status: platform.ServiceStatusActive}
			version := platform.AppVersionEvent{ID: "av-" + name + "-zcp candidate", Name: "zcp candidate", ServiceStackID: name}
			versions[i] = version
			stages.ended["build-"+version.ID] = make(chan struct{})
		}
		stages.WithServices(services).WithAppVersionEvents(versions)
		hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req, "build-1")
			return reply, nil
		})
		report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		source := reviewTestSource{yaml: "zerops: [{setup: api}, {setup: web}, {setup: worker}]"}
		run := previewStageRun{d: d, release: func() {}, deploy: source, repository: "app/code", candidate: candidate, report: &report}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan error, 1)
		go func() { finished <- run.pass(ctx, parts) }()

		synctest.Wait()
		for _, version := range versions {
			process, err := stages.Mock.GetProcess(ctx, "build-"+version.ID)
			if err != nil || process.Status != platform.ProcessStatusPending {
				t.Fatalf("before any build ends, %s must have a pending build, got %v (%v)", version.ServiceStackID, process, err)
			}
		}
		t.Logf("all part builds pending together: %v", names)

		end := func(i int, status, processStatus string) {
			version := versions[i]
			version.Status = status
			id := "build-" + version.ID
			stages.WithServiceAppVersions(version.ServiceStackID, []platform.AppVersionEvent{version}).
				WithProcess(&platform.Process{ID: id, Status: processStatus})
			close(stages.ended[id])
		}
		serving := slices.Clone(services)
		for i := 1; i < len(serving); i++ {
			serving[i].ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: versions[i].ID}
		}
		stages.WithServices(serving)
		for i := 1; i < len(serving); i++ {
			end(i, platform.AppVersionStatusActive, platform.ProcessStatusFinished)
		}
		synctest.Wait()
		if parts[1].result.Outcome != previewOK || parts[2].result.Outcome != previewOK || parts[0].settled() {
			t.Fatalf("web and worker must pass while api is still pending, got api=%q web=%q worker=%q",
				parts[0].result.Outcome, parts[1].result.Outcome, parts[2].result.Outcome)
		}
		end(0, platform.BuildStatusBuildFailed, platform.ProcessStatusFailed)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if result := parts[0].result; result.Outcome != reviewOutcomeFailed || result.Phase != reviewPhaseBuild {
			t.Fatalf("api must fail in build after web and worker pass, got %+v", result)
		}
		t.Log("web and worker passed independently, then api reported a build failure")
	})
}

type previewHeldBuilds struct {
	*platform.Mock
	ended map[string]chan struct{}
}

func (s *previewHeldBuilds) BuildAndDeployAppVersion(ctx context.Context, id, yaml, setup string) (*platform.Process, error) {
	process, err := s.Mock.BuildAndDeployAppVersion(ctx, id, yaml, setup)
	if err != nil {
		return nil, fmt.Errorf("submit stage build: %w", err)
	}
	s.WithProcess(process)
	return process, nil
}

func (s *previewHeldBuilds) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	select {
	case <-s.ended[id]:
		return s.Mock.GetProcess(ctx, id)
	case <-ctx.Done():
		return nil, fmt.Errorf("wait on stage build: %w", ctx.Err())
	}
}

// witness: internal/tools/review_build_run.go | (s.svc == nil || s.found.seen == seenAbsent) → s.svc != nil && s.found.seen == seenLive
// witness: internal/tools/review_build_run.go | case found.seen == seenAbsent && stuck: → case found.seen == seenLive && stuck:
func TestPreviewPass_RBStuck_AStuckCandidateHoldsBackEverySubmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		state previewPartState
		web   []platform.ServiceStack
		built bool
	}{
		{name: "a replaced candidate", state: partUnread, web: []platform.ServiceStack{{ID: "web", Name: "webstage", ProjectID: "project", Status: "ACTIVE"}}, built: true},
		{name: "a submitted candidate that was replaced", state: partSubmitted, web: []platform.ServiceStack{{ID: "web", Name: "webstage", ProjectID: "project", Status: "ACTIVE"}}, built: true},
		{name: "a submitted candidate the stage does not show", state: partSubmitted, web: []platform.ServiceStack{{ID: "web", Name: "webstage", ProjectID: "project", Status: "ACTIVE"}}},
		{name: "a submitted candidate on a stage that does not answer", state: partSubmitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			mock.WithServices(append([]platform.ServiceStack{
				{ID: "stage", Name: "apistage", ProjectID: "project", Status: "ACTIVE"},
				{ID: "worker", Name: "workerstage", ProjectID: "project", Status: "ACTIVE"},
			}, tc.web...))
			if tc.built {
				mock.WithServiceAppVersions("web", []platform.AppVersionEvent{{ID: "replaced", Status: "BACKUP"}}).
					WithAppVersionEvents([]platform.AppVersionEvent{{ID: "replaced", Name: "zcp candidate", ServiceStackID: "web"}})
			}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: "candidate", report: &report}
			api := previewTestBinding()
			worker := previewBinding{stage: hq.PreviewStage{Part: "workerstage", Setup: "api", Stage: "workerstage"}, id: "worker"}
			web := previewBinding{stage: hq.PreviewStage{Part: "webstage", Setup: "api", Stage: "webstage"}, id: "web"}
			parts := []previewPart{
				{binding: api, result: &hq.PreviewBuildPart{PreviewStage: api.stage}},
				{binding: worker, result: &hq.PreviewBuildPart{PreviewStage: worker.stage}},
				{binding: web, state: tc.state, result: &hq.PreviewBuildPart{PreviewStage: web.stage}},
			}
			if err := run.pass(t.Context(), parts); err != nil {
				t.Fatal(err)
			}
			for _, part := range parts[:2] {
				if result := part.result; result.Outcome != reviewUnavailable || result.AppVersionID != "" {
					t.Errorf("ready part was not held back by webstage: %+v", result)
				}
			}
			if len(report.last.Steps) != 0 {
				t.Errorf("reported build progress beside a stuck candidate: %+v", report.last.Steps)
			}
			t.Log("apistage and workerstage were both unavailable with no candidate submitted beside the stuck webstage")
		})
	}
}

type reviewTestSource struct {
	yaml       string
	devServers string
	err        error
}

const reviewTestTree = "cccccccccccccccccccccccccccccccccccccccc"

func (s reviewTestSource) Open(_ context.Context, repository, _ string) (ops.CommitSource, error) {
	if s.err != nil {
		return ops.CommitSource{}, s.err
	}
	if repository != "app/code" {
		return ops.CommitSource{}, errors.New("wrong repository")
	}
	return ops.CommitSource{Tree: reviewTestTree, ZeropsYaml: s.yaml, DevServersJSON: s.devServers, Archive: io.NopCloser(strings.NewReader(""))}, nil
}

func previewAnswerProgress(t *testing.T, req *http.Request, id string) (hq.PreviewBuildProgress, *http.Response) {
	t.Helper()
	var report hq.PreviewBuildProgress
	if err := json.NewDecoder(req.Body).Decode(&report); err != nil {
		t.Errorf("read Progress: %v", err)
	}
	return report, previewTestAnswer(hqtest.PreviewProgress(id, report.Sequence))
}

// witness: internal/tools/review_build_run.go | append([]hq.PreviewBuildStep{}, build.Steps...) → append([]hq.PreviewBuildStep{}, build.Steps[:0]...)
func TestPreviewBuild_RBResumeProgress_InheritedTake_ContinuesRecordedSteps(t *testing.T) {
	t.Parallel()
	buildStarted := hq.PreviewBuildStep{Part: "apistage", Phase: "build", State: "started"}
	built := hq.PreviewBuildStep{Part: "apistage", Phase: "build", State: "passed"}
	deploying := hq.PreviewBuildStep{Part: "apistage", Phase: "deploy", State: "started"}
	deployFailed := hq.PreviewBuildStep{Part: "apistage", Phase: "deploy", State: "failed"}
	workerStarted := hq.PreviewBuildStep{Part: "workerstage", Phase: "build", State: "started"}
	for _, tc := range []struct {
		name     string
		sequence int
		recorded []hq.PreviewBuildStep
		want     []hq.PreviewBuildProgress
	}{
		{
			name: "HQ has recorded progress", sequence: 7, recorded: []hq.PreviewBuildStep{workerStarted, built},
			want: []hq.PreviewBuildProgress{
				{TakeID: "take-1", Sequence: 1, Steps: []hq.PreviewBuildStep{workerStarted, built, deploying}},
				{TakeID: "take-1", Sequence: 8, Steps: []hq.PreviewBuildStep{workerStarted, built, deploying}},
				{TakeID: "take-1", Sequence: 9, Steps: []hq.PreviewBuildStep{workerStarted, built, deployFailed}},
			},
		},
		{
			name: "HQ has no recorded progress",
			want: []hq.PreviewBuildProgress{
				{TakeID: "take-1", Sequence: 1, Steps: []hq.PreviewBuildStep{buildStarted}},
				{TakeID: "take-1", Sequence: 2, Steps: []hq.PreviewBuildStep{buildStarted}},
				{TakeID: "take-1", Sequence: 3, Steps: []hq.PreviewBuildStep{built}},
				{TakeID: "take-1", Sequence: 4, Steps: []hq.PreviewBuildStep{built, deploying}},
				{TakeID: "take-1", Sequence: 5, Steps: []hq.PreviewBuildStep{built, deployFailed}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := previewTestState(t, hqtest.PreviewBuilding)
			build := state.Mate.PreviewBuilds[0]
			api := previewTestBinding()
			api.stage = build.Parts[0].PreviewStage
			worker := previewBinding{stage: hq.PreviewStage{Part: "workerstage", Setup: "worker", Stage: "workerstage"}, id: "worker"}
			build.Parts = append(build.Parts, hq.PreviewBuildPart{PreviewStage: worker.stage, Outcome: "not_run"})
			build.Steps = tc.recorded

			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			name := ops.AppVersionName(previewCandidateName(build.Origin, build.ID, build.Main, build.Head))
			process := reviewTestProcess(name, "RUNNING")
			mock.WithProjectProcesses([]platform.Process{process}).WithServices([]platform.ServiceStack{
				{ID: api.id, Name: "apistage", ProjectID: "project", Status: "ACTIVE"},
				{ID: worker.id, Name: "workerstage", ProjectID: "project", Status: "ACTIVE"},
			}).WithServiceAppVersions(worker.id, []platform.AppVersionEvent{{ID: "worker-version", Status: "BACKUP"}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "worker-version", Name: name, ServiceStackID: worker.id}})
			d.client = &previewJoinedStage{Client: mock, process: process, status: platform.BuildStatusDeployFailed}

			var reports []hq.PreviewBuildProgress
			highest := tc.sequence
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/mate/preview-builds/build-1/progress":
					report, _ := previewAnswerProgress(t, req, "build-1")
					reports = append(reports, report)
					highest = max(highest, report.Sequence)
					return previewTestAnswer(hqtest.PreviewProgress("build-1", highest)), nil
				case "/api/mate/preview-builds/build-1/finish":
					return previewTestAnswer(hqtest.PreviewFailed), nil
				default:
					t.Errorf("unexpected request %s", req.URL.Path)
					return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
				}
			})
			d.httpClient = doer
			result, err := runPreviewBuild(t.Context(), d, previewTestHQ(t, doer), previewTestWork(state, build), []previewBinding{api, worker})
			if err != nil {
				t.Fatal(err)
			}
			if result.TakeID != "take-1" || result.Outcome != hq.PreviewBuildFailed ||
				result.Parts[0].Phase != deployFailed.Phase || result.Parts[1].Outcome != "unavailable" || result.Parts[1].AppVersionID != "worker-version" {
				t.Fatalf("resumed build settled as %+v", result)
			}
			if !reflect.DeepEqual(reports, tc.want) {
				t.Fatalf("resumed reports = %+v, want %+v", reports, tc.want)
			}
			t.Logf("take %s sent %+v and kept the inactive worker version unavailable", result.TakeID, reports)
		})
	}
}

// witness: internal/tools/review_build_run.go | p.last.Sequence == 0 && (sequence > report.Sequence → (sequence > report.Sequence
// witness: internal/tools/review_build_run.go | p.resumed && sequence == report.Sequence → p.resumed && sequence != report.Sequence
func TestPreviewReport_RBProgressReceipt_SequenceMismatch_IsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receipts []int
		requests []int
		resumed  bool
		refused  bool
	}{
		{name: "fresh take", receipts: []int{1, 2}, requests: []int{1, 2}},
		{name: "resumed take whose one report was recorded", receipts: []int{1, 2, 3}, requests: []int{1, 2, 3}, resumed: true},
		{name: "resumed take with an equal receipt of its second report", receipts: []int{7, 8, 8}, requests: []int{1, 8, 9}, resumed: true, refused: true},
		{name: "lower first receipt", receipts: []int{0}, requests: []int{1}, refused: true},
		{name: "higher receipt during the resend", receipts: []int{7, 9}, requests: []int{1, 8}, refused: true},
		{name: "higher receipt after the first report", receipts: []int{7, 8, 10}, requests: []int{1, 8, 9}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests []int
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				report, _ := previewAnswerProgress(t, req, "build-1")
				i := len(requests)
				requests = append(requests, report.Sequence)
				if i >= len(tc.receipts) {
					return nil, errors.New("unexpected progress request")
				}
				if !tc.refused && !tc.resumed {
					want := hq.PreviewBuildProgress{TakeID: "take-1", Sequence: i + 1, Steps: []hq.PreviewBuildStep{
						{Part: "apistage", Phase: "build", State: []string{"started", "passed"}[i]},
					}}
					if !reflect.DeepEqual(report, want) {
						t.Errorf("fresh report = %+v, want %+v", report, want)
					}
				}
				return previewTestAnswer(hqtest.PreviewProgress("build-1", tc.receipts[i])), nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, resumed: tc.resumed,
				last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			err := report.step(t.Context(), "apistage", "build", "started")
			if err == nil {
				err = report.step(t.Context(), "apistage", "build", "passed")
			}
			if tc.refused && !errors.Is(err, errPreviewProgressReceipt) || !tc.refused && err != nil {
				t.Errorf("progress write = %v, want receipt refusal: %t", err, tc.refused)
			}
			if !slices.Equal(requests, tc.requests) {
				t.Errorf("progress sequences = %v, want %v", requests, tc.requests)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | case read.found.seen == seenActive: → case read.found.seen != seenActive:
func TestReviewStage_RBResume_HeadInFlight_WaitsForVersion(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"ACTIVE", "DEPLOY_FAILED"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			binding := previewTestBinding()
			name := previewCandidateName(hq.PreviewBuildAccept, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)
			mock := d.client.(*platform.Mock)
			process := reviewTestProcess(ops.AppVersionName(name), "RUNNING")
			mock.WithProjectProcesses([]platform.Process{process})
			d.client = &previewJoinedStage{Client: mock, process: process, status: status}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			runner := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: name, report: &report}
			part, _, err := previewTestPass(t, &runner, binding, partUnread)
			if err != nil {
				t.Fatal(err)
			}
			want := "ok"
			if status == "DEPLOY_FAILED" {
				want = "failed"
			}
			if part.Outcome != want || part.AppVersionID != "version" {
				t.Fatalf("in-flight stage finished %+v, want %s", part, want)
			}
		})
	}
}

// witness: internal/tools/review_build.go | return partToSubmit → return partUnread
func TestPreviewBuild_RBResumeSubmit_MissingCandidate_SubmitsOnTheTakenStages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		olderVersion bool
	}{
		{name: "empty stage"},
		{name: "unrelated version", olderVersion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			service, err := mock.GetService(t.Context(), "stage")
			if err != nil {
				t.Fatal(err)
			}
			service.Status, service.Ports = platform.ServiceStatusStopped, nil
			mock.WithServices([]platform.ServiceStack{*service})
			if tc.olderVersion {
				mock.WithServiceAppVersions(service.ID, []platform.AppVersionEvent{{ID: "prior", Status: "BACKUP"}}).
					WithAppVersionEvents([]platform.AppVersionEvent{{ID: "prior", Name: "zcp prior", ServiceStackID: service.ID}})
			}
			candidate := previewCandidateName(hq.PreviewBuildAccept, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)
			stage := &previewPublicStage{Mock: mock, service: *service, candidate: candidate}
			d.client = stage
			var finish hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/mate/preview-builds/build-1/progress":
					_, reply := previewAnswerProgress(t, req, "build-1")
					return reply, nil
				case "/api/mate/preview-builds/build-1/finish":
					if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finish.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(hqtest.PreviewUnavailable), nil
					}
					return previewTestAnswer(hqtest.PreviewFinished), nil
				default:
					return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
				}
			})
			binding := previewTestBinding()
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{},
				last: hq.PreviewBuildProgress{TakeID: "take-1", Steps: []hq.PreviewBuildStep{{Part: binding.stage.Part, Phase: "build", State: "started"}}}}
			source := reviewTestSource{yaml: "zerops: [{setup: api}]"}
			run := previewStageRun{d: d, work: &previewWork{}, deploy: source, repository: "app/code", candidate: candidate, report: &report}
			result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
				Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}}
			runErr := run.run(t.Context(), []previewBinding{binding}, &result)
			if _, err := report.complete(t.Context(), result, runErr); err != nil {
				t.Fatal(err)
			}
			active := stage.service.ActiveAppVersion
			if finish.Outcome != hq.PreviewBuildPassed || finish.TakeID != "take-1" || finish.BuiltTree != reviewTestTree ||
				len(finish.Parts) != 1 || active == nil || finish.Parts[0].AppVersionID != active.ID {
				t.Fatalf("inherited take finished as %+v, active version %+v", finish, active)
			}
			t.Logf("inherited take %s submitted %s and finished %s", finish.TakeID, finish.Parts[0].AppVersionID, finish.Outcome)
		})
	}
}

// witness: internal/tools/review_build_take.go | return fmt.Sprintf("preview %x", sum[:16]) → return fmt.Sprintf("preview %x", sum[:14])
func TestPreviewBuild_RBUpdate_ATakeOfAnOlderZcp_IsReadByTheSameRows(t *testing.T) {
	t.Parallel()
	// The record and the version name are what an older zcp left at HQ and on
	// the stage before the update restarted it behind a held stage.
	const record = `{"id":"build-1","repo":"code","number":7,"head":"` + hqtest.PreviewHead + `","main":"` + hqtest.PreviewMain + `","origin":"accept","state":"building","takeId":"take-1",
		"wait":"stage","reason":"stage_lock","retryAt":"2026-11-28T12:05:00Z","steps":[{"part":"apistage","phase":"build","state":"started"}],
		"parts":[{"part":"apistage","setup":"api","stage":"taken.example.test","outcome":"not_run"}],"at":"2026-11-28T12:00:00Z"}`
	const name = "zcp preview c43f2594b55aadb244b9da7eda2e3c27"
	for _, tc := range []struct {
		name    string
		version platform.AppVersionEvent
		active  bool
		creates int
	}{
		{name: "its candidate serves", version: platform.AppVersionEvent{ID: "version", Status: "ACTIVE"}, active: true},
		{name: "its upload was cut", version: platform.AppVersionEvent{ID: "version", Status: "UPLOADING"}, creates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			service, err := mock.GetService(t.Context(), "stage")
			if err != nil {
				t.Fatal(err)
			}
			service.Ports = nil
			if tc.active {
				service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
			}
			named := tc.version
			named.Name, named.ServiceStackID, named.ProjectID = name, "stage", "project"
			mock.WithServices([]platform.ServiceStack{*service}).WithServiceAppVersions("stage", []platform.AppVersionEvent{tc.version}).
				WithAppVersionEvents([]platform.AppVersionEvent{named}).
				WithError("BuildAndDeployAppVersion", errors.New("the stage did not answer"))
			client := &previewSubmission{Client: mock}
			d.client = client
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/progress") {
					_, reply := previewAnswerProgress(t, req, "build-1")
					return reply, nil
				}
				if tc.active {
					return previewTestAnswer(hqtest.PreviewFinished), nil
				}
				return previewTestAnswer(hqtest.PreviewUnavailable), nil
			})
			work := previewTestWork(previewTestState(t, record), previewTestState(t, record).Mate.PreviewBuilds[0])
			report := previewReport{hq: previewTestHQ(t, doer), buildID: "build-1", waits: &work.waits,
				last: hq.PreviewBuildProgress{TakeID: work.build.TakeID, Steps: work.build.Steps}}
			run := previewRunOf(d, work, work.build.Main, reviewTestSource{yaml: "zerops: [{setup: api}]"}, &report)
			binding := previewTestBinding()
			result, err := run.build(t.Context(), []previewBinding{binding}, hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
				Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}})
			want := hq.PreviewBuildUnavailable
			if tc.active {
				want = hq.PreviewBuildPassed
			}
			if err != nil || result.Outcome != want || client.creates != tc.creates {
				t.Fatalf("the older take ended %+v after %d submissions, %v; want %s after %d", result, client.creates, err, want, tc.creates)
			}
		})
	}
}

type previewJoinedStage struct {
	platform.Client
	process platform.Process
	status  string
}

func (s *previewJoinedStage) GetProcess(_ context.Context, _ string) (*platform.Process, error) {
	s.process.Status = platform.ProcessStatusFinished
	if s.status == platform.BuildStatusDeployFailed {
		s.process.Status = platform.ProcessStatusFailed
	}
	s.process.AppVersion.Status = s.status
	s.Client.(*platform.Mock).WithProjectProcesses([]platform.Process{s.process}).
		WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: s.status}})
	if s.status == "ACTIVE" {
		s.Client.(*platform.Mock).WithServices([]platform.ServiceStack{{
			ID: "stage", Name: "apistage", Status: "ACTIVE", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "version"},
		}})
	}
	return &s.process, nil
}

// witness: internal/tools/review_build_run.go | part.read.svc, line, reasonRedaction, → part.read.svc, limitPreviewReason(line), reasonRedaction,
func TestReviewStage_RBFailReason_ReportsVersionBuildDiagnostic(t *testing.T) {
	t.Parallel()
	const (
		publicSetup = "zerops: [{setup: api, deploy: {readinessCheck: {httpGet: {path: /healthz, port: 3000}}}}]"
		readiness   = "the readiness check GET /healthz on port 3000 did not pass"
		built       = "✅ ALL BUILD COMMANDS FINISHED\n┃   PREPARING BUILD.DEPLOY FILES AND FOLDERS   ┃\n✅ BUILD ARTEFACTS READY TO DEPLOY"
		before      = "2026-11-30T10:00:00Z"
		created     = "2026-11-30T10:05:00Z"
		after       = "2026-11-30T10:06:00Z"
		stageValue  = "fixture-stage#value"
		sharedValue = "fixture shared+value"
		managed     = "fixture-managed-value"
		cutValue    = "fixture-value-across-the-reason-limit"
		schemeValue = "fixtureproto"
	)
	runtimeLine := func(at, container, message string) platform.LogEntry {
		return platform.LogEntry{Timestamp: at, Facility: "local0", Tag: "zerops@zerops", ContainerID: container, Message: message}
	}
	servesOn := runtimeLine(before, "previous", "Error: logged before this version")
	cutPrefix := "Error: " + strings.Repeat("é", 278) + " "
	for _, tc := range []struct {
		name, log, want string
		logErr          error
		failed          string
		envRead         string
		setup           string
		private         bool
		runtime         []platform.LogEntry
	}{
		{name: "build command exits", log: "running build commands\nexit 1", want: "exit 1"},
		{name: "builder wrapper follows diagnostic", log: "Error: build command returned exit 1\n[BUILD ERROR] running build commands failed", want: "Error: build command returned exit 1"},
		{name: "long diagnostic", log: "Error: " + strings.Repeat("é", 300), want: "Error: " + strings.Repeat("é", 293)},
		{name: "both environment scopes", log: "Error: " + stageValue + " and " + sharedValue + " (" + url.QueryEscape(sharedValue) + ") with " + managed + " refused",
			want: "Error: [redacted] and [redacted] ([redacted]) with [redacted] refused"},
		{name: "value crosses the reason limit", log: cutPrefix + cutValue + " end", want: cutPrefix + "[redacted] end"},
		{name: "short and masked values", log: "Error: ready returned REDACTED", want: "Error: ready returned REDACTED"},
		{name: "credential shapes and known values", log: "Error: bearer fixture-bearer and " + stageValue, want: "Error: bearer [redacted] and [redacted]"},
		{name: "known value overlaps credential syntax", log: "Error: " + schemeValue + "://user:fixture-userinfo@example.org/path", want: "BUILD_FAILED"},
		{name: "unreadable stage environment", envRead: "GetServiceEnv", log: "Error: unreadable build diagnostic", want: "BUILD_FAILED"},
		{name: "unreadable project environment", envRead: "GetProjectEnv", failed: "DEPLOY_FAILED", setup: publicSetup,
			runtime: []platform.LogEntry{runtimeLine(after, "new", "Error: unreadable runtime diagnostic")}, want: "DEPLOY_FAILED"},
		{name: "unreadable log", logErr: errors.New("log access unavailable"), want: "BUILD_FAILED"},
		{name: "build log reports only success", log: built, want: "BUILD_FAILED"},
		{name: "deploy with an error in its container", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "new", "Error: connect ECONNREFUSED 127.0.0.1:5432"),
				runtimeLine(after, "new", "Listening on 3000"), runtimeLine(after, "previous", "Error: the version still serving")},
			want: "Error: connect ECONNREFUSED 127.0.0.1:5432"},
		{name: "deploy error holds a credential", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{runtimeLine(after, "new", "Error: connect postgres://app:hunter22@db:5432/app?sslmode=off with token=abcd1234 on /hook?key=abcd1234")},
			want:    "Error: connect [redacted] with token=[redacted] on /hook"},
		{name: "deploy without an error line", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "new", "Listening on 3000")}, want: readiness},
		{name: "only the serving version logs an error", failed: "DEPLOY_FAILED", log: built, setup: publicSetup,
			runtime: []platform.LogEntry{servesOn, runtimeLine(after, "previous", "Error: the version still serving")}, want: readiness},
		{name: "private stage keeps its HTTP check", failed: "DEPLOY_FAILED", log: built, private: true,
			setup: "zerops: [{setup: base, deploy: {readinessCheck: {httpGet: {path: /live, port: 8080}}}}, {setup: api, extends: base}]",
			want:  "the readiness check GET /live on port 8080 did not pass"},
		{name: "private worker without an HTTP check", failed: "DEPLOY_FAILED", log: built, private: true,
			setup: "zerops: [{setup: api, deploy: {readinessCheck: {exec: {command: check-worker}}}}]", want: "DEPLOY_FAILED"},
		{name: "unreadable runtime log", failed: "DEPLOY_FAILED", logErr: errors.New("log access unavailable"), setup: publicSetup, want: readiness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, phase := "BUILD_FAILED", reviewPhaseBuild
			if tc.failed != "" {
				status, phase = tc.failed, reviewPhaseDeploy
			}
			containerCreated := created
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock).
				WithServices([]platform.ServiceStack{{ID: "stage", Name: "apistage", ProjectID: "project", Status: "ACTIVE", Ports: []platform.Port{{Port: 3000, Scheme: "http"}}}}).
				WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: status, Build: &platform.BuildInfo{ContainerCreationStart: &containerCreated}}}).
				WithError("SearchAppVersions", errors.New("search unavailable")).
				WithProjectProcesses([]platform.Process{reviewTestProcess("zcp candidate", "FAILED")}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
				WithServiceEnv("stage", []platform.ServiceEnvVar{
					{Key: "APP_VALUE", Content: stageValue, Sensitive: true},
					{Key: "LONG_VALUE", Content: cutValue, Sensitive: true},
					{Key: "SHORT_VALUE", Content: "ready", Sensitive: true},
					{Key: "SCHEME_VALUE", Content: schemeValue, Sensitive: true},
					{Key: ops.GitTokenEnvKey, Content: managed},
					{Key: "MASKED_VALUE", Content: platform.MaskedEnvValue, Sensitive: true},
				}).
				WithProjectEnv([]platform.ProjectEnvVar{
					{Key: "APP_VALUE", Content: sharedValue, Sensitive: true},
					{Key: "MASKED_VALUE", Content: platform.MaskedEnvValue, Sensitive: true},
				})
			if tc.envRead != "" {
				mock.WithError(tc.envRead, errors.New("environment unavailable"))
			}
			d.logFetcher = platform.NewMockLogFetcher().WithError(tc.logErr).WithEntries(append([]platform.LogEntry{
				{Timestamp: after, Facility: "local0", Tag: "zbuilder@version", Message: tc.log},
				{Timestamp: after, Facility: "local0", Tag: "zbuilder@other-version", Message: "exit 2"},
			}, tc.runtime...))
			binding := previewTestBinding()
			if binding.public = !tc.private; binding.public {
				binding.stage.Stage = "api.example"
			}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			})
			report := &previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: tc.setup}, repository: "app/code", candidate: "candidate", report: report}
			part, _, err := previewTestPass(t, &run, binding, partUnread)
			if err != nil || part.Outcome != "failed" || part.Phase != phase || part.AppVersionID != "version" || part.Reason != tc.want {
				t.Fatalf("failed version reported %+v, error %v, want phase %q and reason %q", part, err, phase, tc.want)
			}
		})
	}
}

// witness: internal/tools/review_build.go | return reviewVersion{seen: seenInactive, id: v.ID, status: v.Status} → return reviewVersion{seen: seenAbsent, id: v.ID, status: v.Status}
func TestReviewVersion_RBNeeded_ExistingInactiveCandidate_DoesNotBuildAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, versionStatus, processStatus string
	}{
		{name: "backup", versionStatus: "BACKUP"},
		{name: "deployed but inactive", versionStatus: "DEPLOYED"},
		{name: "completed process without version", processStatus: "FINISHED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock).WithError("BuildAndDeployAppVersion", errors.New("unexpected deployment"))
			if tc.versionStatus != "" {
				mock.WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: tc.versionStatus}}).
					WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", ServiceStackID: "stage", Name: "zcp candidate"}})
			}
			if tc.processStatus != "" {
				mock.WithProjectProcesses([]platform.Process{reviewTestProcess("zcp candidate", tc.processStatus)})
			}
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				progress, reply := previewAnswerProgress(t, req, "build-1")
				t.Errorf("unconfirmed candidate advanced: %+v", progress.Steps)
				return reply, nil
			})
			report := &previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: "candidate", report: report}
			part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if err != nil || part.Outcome != "unavailable" || part.AppVersionID != "version" {
				t.Fatalf("stage = %+v, %v", part, err)
			}
		})
	}
}

// witness: internal/tools/review_build.go | v.Name != name || v.Status == platform.AppVersionStatusUploading { → v.Name != name {
func TestReviewStage_RBCut_InterruptedUpload_CleansBeforeBuild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		deleteErr error
		creates   int
	}{
		{"remove the cut upload", nil, 1},
		{"cleanup is refused", errors.New("delete refused"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			cut := platform.AppVersionEvent{ID: "cut", ProjectID: "project", ServiceStackID: "stage", Name: "zcp candidate", Status: "UPLOADING"}
			mock.WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: cut.ID, Status: cut.Status}}).
				WithAppVersionEvents([]platform.AppVersionEvent{cut}).
				WithError("BuildAndDeployAppVersion", errors.New("the stage did not answer"))
			if tc.deleteErr != nil {
				mock.WithError("DeleteAppVersion", tc.deleteErr)
			}
			client := &previewSubmission{Client: mock}
			d.client = client
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			runner := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: "candidate", report: &report}
			binding := previewTestBinding()
			part, _, err := previewTestPass(t, &runner, binding, partUnread)
			if err != nil || part.Outcome != "unavailable" || client.creates != tc.creates {
				t.Fatalf("cut upload: part %+v, creations %d, error %v", part, client.creates, err)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | return nil, reviewVersion{}, fmt.Errorf("stage version %s is not yet in the name search", versions[i].ID) → continue
func TestReviewStage_RBName_SearchLag_DoesNotBuildAgain(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	d.client.(*platform.Mock).WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: "BACKUP"}})
	_, _, err := reviewReadStageVersion(t.Context(), d, "stage", "candidate", "")
	if err == nil || !strings.Contains(err.Error(), "not yet in the name search") {
		t.Fatalf("nameless candidate gave %v", err)
	}
}

// witness: internal/tools/review_build_run.go | part.result.AppVersionID = part.read.found.id → part.result.AppVersionID = ""
func TestReviewStage_RBCurrent_ActiveVersion_ProbesWithoutRebuilding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		public, live bool
		httpStatus   int
		want         string
	}{
		{"private worker", false, true, 0, "ok"},
		{"healthy public", true, true, 200, "ok"},
		{"unhealthy public", true, true, 503, "failed"},
		{"stopped worker", false, false, 0, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			binding := previewTestBinding()
			binding.public = tc.public
			name := previewCandidateName(hq.PreviewBuildAccept, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)
			service := platform.ServiceStack{ID: "stage", Name: "apistage", Status: "STOPPED", SubdomainAccess: tc.public, ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "version"}}
			if tc.live {
				service.Status = "ACTIVE"
			}
			if tc.public {
				service.Ports = []platform.Port{{Port: 80, Scheme: "http"}}
			}
			if err := workflow.WriteServiceMeta(d.stateDir, &workflow.ServiceMeta{Hostname: "apistage", Mode: topology.ModeStage}); err != nil {
				t.Fatal(err)
			}
			d.client.(*platform.Mock).WithServices([]platform.ServiceStack{service}).
				WithProject(&platform.Project{ID: "project", SubdomainHost: "test.prg1.zerops.app"}).
				WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: "ACTIVE"}}).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", Name: ops.AppVersionName(name), ServiceStackID: "stage"}}).
				WithError("CreateAppVersion", errors.New("must not create a version"))
			var probes int
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				probes++
				if req.URL.String() != "https://apistage-test.prg1.zerops.app/ready" {
					t.Errorf("unexpected probe %s", req.URL)
				}
				return &http.Response{StatusCode: tc.httpStatus, Body: http.NoBody}, nil
			})
			var reports []hq.PreviewBuildProgress
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/mate/preview-builds/build-1/progress" {
					t.Errorf("unexpected report %s", req.URL.Path)
				}
				report, answer := previewAnswerProgress(t, req, "build-1")
				reports = append(reports, report)
				return answer, nil
			})
			source := reviewTestSource{yaml: "zerops:\n  - setup: base\n    run:\n      healthCheck:\n        httpGet:\n          path: /ready\n  - setup: api\n    extends: base\n"}
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: source, repository: "app/code", candidate: name, report: &report}
			part, _, err := previewTestPass(t, &run, binding, partUnread)
			if err != nil || part.Outcome != tc.want || part.AppVersionID != "version" || part.Part != "apistage" || (tc.httpStatus > 0) != (probes > 0) {
				t.Fatalf("active part = %+v, %v, probes %d", part, err, probes)
			}
			if tc.want == "failed" && (part.Phase != "health" || part.Reason == "") {
				t.Errorf("unhealthy part lacks diagnosis: %+v", part)
			}
			if len(reports) != 2 || len(reports[0].Steps) != 1 || reports[0].Steps[0].Phase != "health" || reports[0].Steps[0].State != "started" {
				t.Errorf("an active candidate reports only its health: %+v", reports)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | part.Part, access, listener) → part.Part, access, false)
func TestPreviewStage_RBPublicAccess_FinishReportsTheDeployedAddress(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../e2e/recordings/project-service-stack.json")
	if err != nil {
		t.Fatal(err)
	}
	var recording struct {
		Value struct {
			List []platform.ServiceStack `json:"list"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &recording); err != nil {
		t.Fatal(err)
	}
	unrouted, err := ops.FindService(recording.Value.List, "app")
	if err != nil || unrouted.SubdomainAccess {
		t.Fatalf("recording needs a service with access off: %v", err)
	}
	serving, err := ops.FindService(recording.Value.List, "febridge")
	if err != nil {
		t.Fatal(err)
	}
	const subdomain = "https://apistage-test.prg1.zerops.app"
	const domain = "https://stage.example"
	for _, tc := range []struct {
		name       string
		intent     topology.PublicAccessIntent
		domain     bool
		failEnable bool
		retry      bool
		wantURL    string
	}{
		{name: "auto", intent: topology.PublicAccessAuto, wantURL: subdomain},
		{name: "explicit subdomain", intent: topology.PublicAccessSubdomain, wantURL: subdomain},
		{name: "private", intent: topology.PublicAccessNone},
		{name: "custom domain", intent: topology.PublicAccessAuto, domain: true, wantURL: domain},
		{name: "failed enable", intent: topology.PublicAccessAuto, failEnable: true},
		{name: "failed enable can recover", intent: topology.PublicAccessAuto, failEnable: true, retry: true, wantURL: subdomain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			service := *unrouted
			service.ID, service.Name, service.ProjectID = "stage", "apistage", d.rt.ProjectID
			mock := d.client.(*platform.Mock).WithServices([]platform.ServiceStack{service}).
				WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
			if tc.domain {
				mock.WithPublicHTTPRoutings(platform.PublicHTTPRouting{
					SSLEnabled: true, Domains: []platform.PublicHTTPDomain{{Name: "stage.example"}},
					Locations: []platform.PublicHTTPLocation{{ServiceID: service.ID, Port: 80, Path: "/"}},
				})
			}
			meta := &workflow.ServiceMeta{Hostname: "apidev", Mode: topology.PlanModeStandard,
				Stages: []topology.StageRef{{Hostname: service.Name, SetupName: "api"}}}
			meta.SetPublicAccess(service.Name, topology.PublicAccessRecord{Intent: tc.intent})
			if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
				t.Fatal(err)
			}
			candidate := "candidate"
			// The stopped service has no ports. The deployed service uses a
			// recorded HTTP port and keeps access off until the enable settles.
			client := &previewPublicStage{Mock: mock, service: service, ports: serving.Ports, candidate: candidate, failEnable: tc.failEnable}
			d.client = client
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if tc.wantURL == "" || req.URL.String() != tc.wantURL && req.URL.String() != tc.wantURL+"/ready" {
					t.Errorf("unexpected HTTP request %s", req.URL)
				}
				if !tc.domain && !client.service.SubdomainAccess {
					t.Error("the probe ran before Zerops enabled the route")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			var finished hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/finish") {
					if err := json.NewDecoder(req.Body).Decode(&finished); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finished.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(hqtest.PreviewUnavailable), nil
					}
					return previewTestAnswer(hqtest.PreviewFinished), nil
				}
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}, waits: &previewWaits{}}
			if tc.retry {
				report.waits.retryAt = func(context.Context, time.Time) error { return nil }
			}
			source := reviewTestSource{yaml: "zerops:\n  - setup: api\n    run:\n      healthCheck:\n        httpGet:\n          path: /ready\n"}
			run := previewStageRun{d: d, work: &previewWork{}, deploy: source, repository: "app/code", candidate: candidate, report: &report}
			binding := previewTestBinding()
			result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead, Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage}}}
			runErr := run.run(t.Context(), []previewBinding{binding}, &result)
			if _, err := report.complete(t.Context(), result, runErr); err != nil {
				t.Fatal(err)
			}
			want := hq.PreviewBuildPassed
			if tc.failEnable && !tc.retry {
				want = hq.PreviewBuildUnavailable
			}
			part := finished.Parts[0]
			if finished.Outcome != want || part.AppVersionID != client.service.ActiveAppVersion.ID || part.PreviewStage != binding.stage {
				t.Fatalf("finish = %s with %+v, want %s for the deployed candidate", finished.Outcome, part, want)
			}
			if client.service.SubdomainAccess != (tc.wantURL == subdomain) {
				t.Errorf("final subdomain access = %t for %q", client.service.SubdomainAccess, tc.wantURL)
			}
			if tc.wantURL == "" {
				if part.Probe != nil || want == hq.PreviewBuildUnavailable && part.Reason == "" {
					t.Errorf("part without a route = %+v", part)
				}
			} else if part.Probe == nil || part.Probe.URL != tc.wantURL+"/ready" || part.Probe.Status == nil || *part.Probe.Status != http.StatusOK {
				t.Errorf("probe = %+v, want %s/ready with HTTP 200", part.Probe, tc.wantURL)
			}
		})
	}
}

type previewPublicStage struct {
	*platform.Mock
	service    platform.ServiceStack
	ports      []platform.Port
	candidate  string
	failEnable bool
}

func (s *previewPublicStage) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	if s.service.Status == platform.ServiceStatusActive {
		return nil, errors.New("the candidate is already active")
	}
	s.service.Status, s.service.Ports = platform.ServiceStatusActive, s.ports
	s.service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: id}
	process := reviewTestProcess(ops.AppVersionName(s.candidate), platform.ProcessStatusFinished)
	process.AppVersion.ID = id
	s.WithServices([]platform.ServiceStack{s.service}).WithProcess(&process).WithProjectProcesses([]platform.Process{process}).
		WithServiceAppVersions(s.service.ID, []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusActive}})
	return &process, nil
}

func (s *previewPublicStage) EnableSubdomainAccess(_ context.Context, _ string) (*platform.Process, error) {
	process := &platform.Process{ID: "enable-route", Status: platform.ProcessStatusFailed}
	if s.failEnable {
		s.failEnable = false
		return process, nil
	}
	process.Status = platform.ProcessStatusFinished
	s.WithProcess(process)
	s.service.SubdomainAccess = true
	s.WithServices([]platform.ServiceStack{s.service})
	return &platform.Process{ID: process.ID, Status: platform.ProcessStatusPending}, nil
}

// witness: internal/tools/review_build_run.go | errors.As(err, &setupErr) → !errors.As(err, &setupErr)
func TestReviewStage_RBSetupFail_InvalidSetup_ReportsFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		yaml, want string
		err        error
	}{
		{yaml: "zerops: [", want: "read stage setup"},
		{yaml: "zerops: [{setup:other}]", want: "setup api is not in the version's zerops.yaml"},
		{err: &ops.MissingDeployConfigError{Tree: "abc"}, want: "commit abc has no zerops.yaml or zerops.yml"},
	} {
		d := previewTestDeps(t)
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req, "build-1")
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		runner := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: tc.yaml, err: tc.err}, repository: "app/code", candidate: "candidate", report: &report}
		binding := previewTestBinding()
		part, _, err := previewTestPass(t, &runner, binding, partUnread)
		if err != nil || part.Outcome != "failed" || part.Phase != "build" || !strings.Contains(part.Reason, tc.want) {
			t.Errorf("invalid setup: %+v, error %v", part, err)
		}
	}
}

// witness: internal/tools/review_build_run.go | errors.As(err, &conflict) → !errors.As(err, &conflict)
func TestReviewStage_RBConflict_MergeConflictError_ReportsFiles(t *testing.T) {
	t.Parallel()
	for _, files := range [][]string{{"app.go"}, {"api.go", "web.go"}} {
		d := previewTestDeps(t)
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req, "build-1")
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{err: &ops.MergeConflictError{Paths: files}}, repository: "app/code", candidate: "candidate", report: &report}
		binding := previewTestBinding()
		part, _, err := previewTestPass(t, &run, binding, partUnread)
		if err != nil || part.Outcome != "failed" || !strings.Contains(part.Reason, strings.Join(files, ", ")) {
			t.Fatalf("conflicted setup: %+v, error %v", part, err)
		}
	}
}

// witness: internal/tools/review_build_run.go | if !errors.As(err, &fetch) { → if platform.ClassOf(err) == platform.ClassUnreachable || !errors.As(err, &fetch) {
// witness: internal/tools/review_build_run.go | return part.wait(submitUnasked, reason), nil → return part.wait(submitRefused, reason), nil
// witness: internal/tools/review_build_run.go | return reviewUnavailable, reason → return reviewOutcomeFailed, reason
func TestPreviewBuild_RBSource_UnreachableGit_ReportsTheSourceFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, phase, version string
		cause                error
		refused              bool
	}{
		{name: "refused before submission", phase: "build", cause: &hq.RefusedError{Status: http.StatusForbidden}, refused: true},
		{name: "refused for an active candidate", phase: "health", version: "version", cause: &hq.RefusedError{Status: http.StatusForbidden}, refused: true},
		{name: "unanswered before submission", phase: "build", cause: io.ErrUnexpectedEOF},
		{name: "unanswered for an active candidate", phase: "health", version: "version", cause: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				mock := d.client.(*platform.Mock)
				if tc.version != "" {
					service, err := mock.GetService(t.Context(), "stage")
					if err != nil {
						t.Fatal(err)
					}
					service.Ports = nil
					service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: tc.version}
					mock.WithServices([]platform.ServiceStack{*service}).
						WithServiceAppVersions(service.ID, []platform.AppVersionEvent{{ID: tc.version, Status: "ACTIVE"}}).
						WithAppVersionEvents([]platform.AppVersionEvent{{ID: tc.version, Name: "zcp candidate", ServiceStackID: service.ID}})
				}
				diagnostic := fmt.Errorf("git fetch: %w", tc.cause)
				source := reviewTestSource{err: &ops.PreviewFetchError{Err: diagnostic}}
				var finish hq.PreviewBuildFinish
				var steps []hq.PreviewBuildStep
				waits := 0
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/progress":
						progress, reply := previewAnswerProgress(t, req, "build-1")
						if progress.Wait != "" {
							waits++
						}
						steps = progress.Steps
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
							return nil, fmt.Errorf("decode Preview finish: %w", err)
						}
						if finish.Outcome == hq.PreviewBuildUnavailable {
							return previewTestAnswer(hqtest.PreviewUnavailable), nil
						}
						return previewTestAnswer(hqtest.PreviewFailed), nil
					default:
						return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
					}
				})
				var journal []string
				report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
					waits: &previewWaits{retryAt: func(context.Context, time.Time) error { return nil }},
					log:   func(line string) { journal = append(journal, line) }}
				run := previewStageRun{d: d, work: &previewWork{}, deploy: source, repository: "app/code", candidate: "candidate", report: &report}
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
					Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				if _, err := report.complete(t.Context(), result, runErr); err != nil {
					t.Fatal(err)
				}
				outcome, phase, state, tries := "unavailable", "", "started", 3
				if tc.refused {
					outcome, phase, state, tries = "failed", tc.phase, "failed", 0
				}
				if string(finish.Outcome) != outcome || len(finish.Parts) != 1 || waits != tries {
					t.Fatalf("HQ received %+v after %d waits, want %s after %d", finish, waits, outcome, tries)
				}
				part := finish.Parts[0]
				if part.Outcome != outcome || part.Phase != phase || part.AppVersionID != tc.version ||
					!strings.Contains(part.Reason, "source") || !strings.Contains(part.Reason, "HQ") || strings.Contains(part.Reason, diagnostic.Error()) {
					t.Errorf("HQ received %+v, want the source failure for %s", part, tc.phase)
				}
				if len(steps) == 0 || steps[len(steps)-1] != (hq.PreviewBuildStep{Part: binding.stage.Part, Phase: tc.phase, State: state}) {
					t.Errorf("HQ progress ended at %+v, want a %s %s", steps, state, tc.phase)
				}
				if !slices.ContainsFunc(journal, func(line string) bool {
					return strings.Contains(line, "build-1") && strings.Contains(line, binding.stage.Part) && strings.Contains(line, diagnostic.Error())
				}) {
					t.Errorf("journal %q is missing the build, part or Git diagnostic", journal)
				}
				t.Logf("HQ finished %s with %q after %d waits, journal %q", finish.Outcome, part.Reason, waits, journal)
			})
		})
	}
}

// witness: internal/tools/review_build_take.go | d.stateDir, stage.id, onWait → d.stateDir, string(stage.stage.Setup), onWait
func TestPreviewLock_RBWait_ConcurrentTakesShareOneStageLock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		queued := previewTestState(t, hqtest.PreviewQueued)
		build := queued.Mate.PreviewBuilds[0]
		binding := previewTestBinding()
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()
		holding := make(chan struct{})
		first := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/take") {
				return previewTestAnswer(hqtest.PreviewTaken), nil
			}
			close(holding)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		done := make(chan error, 1)
		go func() {
			done <- executePreviewBuild(firstCtx, d, first, previewTestWork(queued, build), []previewBinding{binding})
		}()
		<-holding

		// The same stage may be described by another setup in another
		// build. The lock belongs to the service ID.
		binding.stage.Setup = "other"
		next := previewTestState(t, strings.Replace(hqtest.PreviewQueued, "build-1", "build-2", 1))
		finished := false
		second := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, "/take"):
				return previewTestAnswer(strings.Replace(hqtest.PreviewTaken, "build-1", "build-2", 1)), nil
			case strings.HasSuffix(req.URL.Path, "/progress"):
				report, _ := previewAnswerProgress(t, req, "build-2")
				t.Errorf("contended stage reported %+v", report)
				return previewTestRefusal(http.StatusConflict, hqtest.PreviewEnded), nil
			default:
				finished = true
				var result hq.PreviewBuildFinish
				if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
					return nil, err
				}
				if result.Outcome != "unavailable" || len(result.Parts) != 1 || result.Parts[0].Outcome != "not_run" {
					t.Errorf("unavailable Finish = %+v", result)
				}
				return previewTestAnswer(strings.Replace(hqtest.PreviewUnavailable, "build-1", "build-2", 1)), nil
			}
		})
		start := time.Now()
		work := previewTestWork(next, next.Mate.PreviewBuilds[0])
		err := executePreviewBuild(t.Context(), d, second, work, []previewBinding{binding})
		if err != nil || !finished || time.Since(start) != 0 {
			t.Fatalf("second take: finished %t after %s, error %v", finished, time.Since(start), err)
		}
		cancelFirst()
		<-done
	})
}

type previewLineReport struct {
	at       time.Duration
	progress hq.PreviewBuildProgress
}

// previewLineRun runs the observer over builds whose candidates have failed,
// so each ends at its first stage step. A gated build holds its stage there.
type previewLineRun struct {
	t       *testing.T
	d       devGitDeps
	start   time.Time
	changed chan hq.MateRead
	gates   map[string]chan struct{}
	// unanswered is how many of a build's reports HQ does not answer.
	unanswered map[string]int
	deps       func() devGitDeps
	mu         sync.Mutex
	state      previewStateFixture
	reports    map[string][]previewLineReport
	finishes   map[string]hq.PreviewBuildFinish
}

func newPreviewLineRun(t *testing.T, builds ...hq.PreviewBuild) *previewLineRun {
	t.Helper()
	r := &previewLineRun{t: t, d: previewTestDeps(t), start: time.Now(), changed: make(chan hq.MateRead, 1), gates: make(map[string]chan struct{}), unanswered: make(map[string]int),
		reports: make(map[string][]previewLineReport), finishes: make(map[string]hq.PreviewBuildFinish)}
	r.deps = func() devGitDeps { return r.d }
	services := make([]platform.ServiceStack, 0, 2)
	processes := make([]platform.Process, 0, 6)
	mock := r.d.client.(*platform.Mock)
	for _, repo := range []string{"code", "web"} {
		dev, stage := "apidev", "apistage"
		id := "stage"
		if repo == "web" {
			dev, stage, id = "webdev", "webstage", "web"
		}
		meta := &workflow.ServiceMeta{Hostname: dev, HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo},
			Stages: []topology.StageRef{{Hostname: stage, SetupName: "api"}}}
		if err := workflow.WriteServiceMeta(r.d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
		services = append(services, platform.ServiceStack{ID: id, Name: stage, ProjectID: "project", Status: "ACTIVE"})
		versions := make([]platform.AppVersionEvent, 0, 3)
		for _, build := range []string{"a", "b", "c"} {
			version := build + "-" + id
			processes = append(processes, platform.Process{ID: version, ActionName: "stack.build", Status: platform.ProcessStatusFailed,
				ServiceStacks: []platform.ServiceStackRef{{ID: id}}, AppVersion: &platform.ProcessAppVersion{ID: version,
					Name: ops.AppVersionName(previewCandidateName(hq.PreviewBuildAccept, build, hqtest.PreviewMain, hqtest.PreviewHead))}})
			versions = append(versions, platform.AppVersionEvent{ID: version, Status: platform.BuildStatusBuildFailed})
		}
		mock.WithServiceAppVersions(id, versions)
	}
	mock.WithServices(services).WithProjectProcesses(processes)
	r.d.httpClient = checkLogDoer(r.answer)
	r.state = previewTestState(t, "")
	main := hqtest.PreviewMain
	r.state.Mate.Repos = append(r.state.Mate.Repos, hq.MateRepo{Name: "web", MainHead: &main})
	r.state.Mate.PreviewBuilds = builds
	return r
}

func previewLineBuild(t *testing.T, fixture, id, repo string) hq.PreviewBuild {
	t.Helper()
	build := previewTestState(t, strings.NewReplacer("build-1", id, "take-1", "take-"+id).Replace(fixture)).Mate.PreviewBuilds[0]
	build.Repo = repo
	return build
}

func (r *previewLineRun) answer(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/mate/recipe/mate" {
		return previewTestAnswer(hqtest.PreviewTierAbsent), nil
	}
	id, operation, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/api/mate/preview-builds/"), "/")
	receipt := strings.NewReplacer("build-1", id, "take-1", "take-"+id)
	switch operation {
	case "take":
		return previewTestAnswer(receipt.Replace(hqtest.PreviewTaken)), nil
	case "progress":
		report, reply := previewAnswerProgress(r.t, req, id)
		r.mu.Lock()
		r.reports[id] = append(r.reports[id], previewLineReport{time.Since(r.start), report})
		unanswered := r.unanswered[id] > 0
		if unanswered {
			r.unanswered[id]--
		}
		r.mu.Unlock()
		if unanswered {
			return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
		}
		if gate := r.gates[id]; gate != nil && len(report.Steps) > 0 {
			select {
			case <-gate:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return reply, nil
	case "finish":
		var result hq.PreviewBuildFinish
		if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
			return nil, err
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.finishes[id] = result
		return previewTestAnswer(receipt.Replace(strings.Replace(hqtest.PreviewFailed, "failed", string(result.Outcome), 1))), nil
	default:
		return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
	}
}

func (r *previewLineRun) watch() {
	ctx, cancel := context.WithCancel(r.t.Context())
	r.t.Cleanup(cancel)
	o := previewObserver{read: func() hq.MateRead {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.state.read()
	}, deps: func(context.Context) (devGitDeps, bool) { return r.deps(), true },
		log: func(line string) { r.t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
	r.changed <- o.read()
	go o.run(ctx, r.changed, nil)
	synctest.Wait()
}

func (r *previewLineRun) queue(builds ...hq.PreviewBuild) {
	r.mu.Lock()
	mate := *r.state.Mate
	mate.PreviewBuilds = builds
	r.state.Mate = &mate
	read := r.state.read()
	r.mu.Unlock()
	r.changed <- read
	synctest.Wait()
}

// finished is the result a build's Finish reported, if it did.
func (r *previewLineRun) finished(id string) (hq.PreviewBuildFinish, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result, ended := r.finishes[id]
	return result, ended
}

// reported are a build's reports, in order.
func (r *previewLineRun) reported(id string) []hq.PreviewBuildProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	reports := make([]hq.PreviewBuildProgress, 0, len(r.reports[id]))
	for _, report := range r.reports[id] {
		reports = append(reports, report.progress)
	}
	return reports
}

// steps are a build's reports of a stage step, in order.
func (r *previewLineRun) steps(id string) []previewLineReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(r.reports[id]), func(report previewLineReport) bool { return len(report.progress.Steps) == 0 })
}

// waits are the times a build's waits for a held stage were reported at.
func (r *previewLineRun) waits(id string) []time.Duration {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var waits []time.Duration
	for _, report := range r.reports[id] {
		if report.progress.Wait == "" {
			continue
		}
		if report.progress.Wait != "stage" || report.progress.Reason != "stage_lock" || report.progress.RetryAt != "" {
			r.t.Fatalf("%s reported the wait %+v", id, report.progress)
		}
		waits = append(waits, report.at)
	}
	return waits
}

// witness: internal/tools/review_build.go | next.Holder = observed.holder → next.Holder = ""
// witness: internal/tools/review_build_run.go | if holder == reportedHolder || holderReportErr != nil { → if holder != reportedHolder || holderReportErr != nil {
func TestPreviewWatch_RBHolder_ReportsOnlyABuildThatHoldsAStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		foreign    bool
	}{
		{name: "older build holds the stage", want: "a"},
		{name: "older build itself waits for an unidentified writer", foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				a := previewLineBuild(t, hqtest.PreviewQueued, "a", "code")
				b := previewLineBuild(t, hqtest.PreviewQueued, "b", "code")
				r := newPreviewLineRun(t, a)
				if tc.foreign {
					unlock, err := ops.LockStage(t.Context(), r.d.stateDir, "stage")
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
				} else {
					r.gates["a"] = make(chan struct{})
				}
				r.watch()
				r.queue(a, b)
				reports := r.reported("b")
				if len(reports) != 1 || reports[0].Reason != previewStageLocked || reports[0].Holder != tc.want {
					t.Fatalf("wait reports = %+v, want one stage lock wait with holder %q", reports, tc.want)
				}
				if !tc.foreign {
					close(r.gates["a"])
					synctest.Wait()
					reports = r.reported("b")
					if len(reports) < 2 || reports[1].Wait != "" || reports[1].Holder != "" {
						t.Errorf("reports after release = %+v, want the wait and holder cleared", reports)
					}
				}
			})
		})
	}
	t.Run("older build takes the stage after the wait began", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			a := previewLineBuild(t, hqtest.PreviewBuilding, "a", "code")
			b := previewLineBuild(t, hqtest.PreviewBuilding, "b", "code")
			r := newPreviewLineRun(t, a, b)
			r.gates["a"] = make(chan struct{})
			defer close(r.gates["a"])
			inventory := make(chan struct{})
			slow := r.d
			slow.client = &previewSlowInventory{Client: r.d.client, answer: inventory}
			first := true
			r.deps = func() devGitDeps {
				if first {
					first = false
					return slow
				}
				return r.d
			}
			r.watch()
			reports := r.reported("b")
			before := len(reports)
			if before == 0 || reports[before-1].Reason != previewStageLocked || reports[before-1].Holder != "" {
				t.Errorf("reports before the build ahead holds = %+v, want an unnamed stage lock wait", reports)
			}
			close(inventory)
			synctest.Wait()
			reports = r.reported("b")
			if len(reports) != before+1 || reports[len(reports)-1].Reason != previewStageLocked || reports[len(reports)-1].Holder != "a" {
				t.Fatalf("reports after the build ahead holds = %+v, want the wait reported again with holder a", reports)
			}
		})
	})
}

// witness: internal/tools/review_build.go | if last.Wait == "" { → if last.Wait != "" {
// witness: internal/tools/review_build_run.go | = build.Wait, build.Reason, build.RetryAt → = "", build.Reason, build.RetryAt
// witness: internal/tools/review_build_run.go | waitCtx, cancel := context.WithCancel(ctx) → waitCtx, cancel := context.WithCancel(ctx); cancel()
func TestPreviewWatch_RBRelease_AHeldStageIsTakenOnItsRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := previewLineBuild(t, hqtest.PreviewQueued, "a", "code")
		b := previewLineBuild(t, hqtest.PreviewQueued, "b", "code")
		r := newPreviewLineRun(t, a)
		r.gates["a"] = make(chan struct{})
		r.watch()
		r.queue(a, b)
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		_, ended := r.finished("b")
		if waits := r.waits("b"); ended || !slices.Equal(waits, []time.Duration{0}) || len(r.steps("b")) != 0 {
			t.Fatalf("behind a build of three hours: ended %t, waits %v, steps %+v", ended, waits, r.steps("b"))
		}
		close(r.gates["a"])
		synctest.Wait()
		steps := r.steps("b")
		if len(steps) == 0 {
			t.Fatal("the stage was released and the build behind it did not start")
		}
		if held := r.reported("b")[1]; !reflect.DeepEqual(held, hq.PreviewBuildProgress{TakeID: "take-b", Sequence: 2, Steps: []hq.PreviewBuildStep{}}) {
			t.Errorf("holding the stage reported %+v, want the same steps and no wait", held)
		}
		first := steps[0].progress
		if !slices.Equal(first.Steps, []hq.PreviewBuildStep{{Part: "apistage", Phase: "build", State: "started"}}) || first.Wait != "" || first.Reason != "" || first.RetryAt != "" {
			t.Errorf("first step after the wait = %+v", first)
		}
		if waits := r.waits("b"); len(waits) != 1 {
			t.Errorf("waits reported after the release: %v", waits)
		}
		t.Logf("a ended its hold at 3h, b reported its first step at %s", steps[0].at)
	})
	synctest.Test(t, func(t *testing.T) {
		resumed := previewLineBuild(t, hqtest.PreviewBuilding, "a", "code")
		resumed.Wait, resumed.Reason = "stage", "stage_lock"
		r := newPreviewLineRun(t, resumed)
		r.watch()
		if reports := r.reported("a"); len(reports) == 0 || !reflect.DeepEqual(reports[0], hq.PreviewBuildProgress{TakeID: "take-a", Sequence: 1, Steps: []hq.PreviewBuildStep{}}) {
			t.Errorf("a resumed build that holds its stage reported %+v, want its recorded wait cleared first", reports)
		}
	})
}

// witness: internal/tools/review_build_watch.go | return slices.Contains(place.parts, part) → return !slices.Contains(place.parts, part)
func TestPreviewWatch_RBTurn_WaitingBuildsGetTheStageInTakeOrder(t *testing.T) {
	t.Parallel()
	started := func(t *testing.T, r *previewLineRun, want ...string) {
		t.Helper()
		time.Sleep(time.Second)
		synctest.Wait()
		var got []string
		for _, id := range []string{"a", "b", "c"} {
			if len(r.steps(id)) > 0 {
				got = append(got, id)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("started builds %v, want %v", got, want)
		}
	}
	t.Run("the stage is released", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			a, b, c := previewLineBuild(t, hqtest.PreviewQueued, "a", "code"), previewLineBuild(t, hqtest.PreviewQueued, "b", "code"), previewLineBuild(t, hqtest.PreviewQueued, "c", "code")
			r := newPreviewLineRun(t, a, b)
			r.gates["a"], r.gates["b"] = make(chan struct{}), make(chan struct{})
			r.watch()
			time.Sleep(20 * time.Millisecond)
			r.queue(a, b, c)
			waitsB, waitsC := r.waits("b"), r.waits("c")
			if len(waitsB) == 0 || len(waitsC) == 0 {
				t.Fatalf("behind a held stage: b waits %v, c waits %v", waitsB, waitsC)
			}
			// The later build is the next to look at the lock.
			time.Sleep(40 * time.Millisecond)
			close(r.gates["a"])
			started(t, r, "a", "b")
			close(r.gates["b"])
			started(t, r, "a", "b", "c")
		})
	})
	t.Run("the build ahead is withdrawn", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			a, b, c := previewLineBuild(t, hqtest.PreviewQueued, "a", "code"), previewLineBuild(t, hqtest.PreviewQueued, "b", "code"), previewLineBuild(t, hqtest.PreviewQueued, "c", "code")
			r := newPreviewLineRun(t, a, b, c)
			r.gates["a"] = make(chan struct{})
			r.watch()
			r.queue(a, c)
			close(r.gates["a"])
			started(t, r, "a", "c")
			if _, ended := r.finished("b"); ended {
				t.Error("the withdrawn build wrote a result")
			}
		})
	})
	t.Run("the builds are resumed", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newPreviewLineRun(t, previewLineBuild(t, hqtest.PreviewBuilding, "a", "code"), previewLineBuild(t, hqtest.PreviewBuilding, "b", "code"))
			r.gates["a"] = make(chan struct{})
			slow := r.d
			inventory := make(chan struct{})
			slow.client = &previewSlowInventory{Client: r.d.client, answer: inventory}
			first := true
			r.deps = func() devGitDeps {
				if first {
					first = false
					return slow
				}
				return r.d
			}
			r.watch()
			started(t, r)
			close(inventory)
			started(t, r, "a")
			close(r.gates["a"])
			started(t, r, "a", "b")
		})
	})
	t.Run("a build of another stage waits for nothing", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newPreviewLineRun(t, previewLineBuild(t, hqtest.PreviewQueued, "a", "code"), previewLineBuild(t, hqtest.PreviewQueued, "b", "code"), previewLineBuild(t, hqtest.PreviewQueued, "c", "web"))
			r.gates["a"] = make(chan struct{})
			r.watch()
			started(t, r, "a", "c")
			if len(r.waits("c")) != 0 {
				t.Errorf("a free stage was waited for: %v", r.waits("c"))
			}
		})
	})
}

type previewSlowInventory struct {
	platform.Client
	answer chan struct{}
}

func (s *previewSlowInventory) ListServicesDirect(ctx context.Context, project string) ([]platform.ServiceStack, error) {
	select {
	case <-s.answer:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.Client.ListServicesDirect(ctx, project)
}

// witness: internal/tools/review_build_watch.go | if delay == 0 && work.build.State == hq.PreviewBuildBuilding { → if delay == 0 && work.build.State == hq.PreviewBuildQueued {
func TestPreviewWatch_RBUnreadStages_ATakenBuildEndsWithItsFinish(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		build := previewLineBuild(t, hqtest.PreviewBuilding, "a", "code")
		r := newPreviewLineRun(t, build)
		r.d.client.(*platform.Mock).WithError("ListServicesDirect", errors.New("the stages did not answer"))
		r.watch()
		time.Sleep(22 * time.Minute)
		synctest.Wait()
		want := hq.PreviewBuildFinish{TakeID: "take-a", Head: hqtest.PreviewHead, Outcome: hq.PreviewBuildUnavailable, Reason: "the stage inventory could not be read",
			Parts: []hq.PreviewBuildPart{{PreviewStage: build.Parts[0].PreviewStage, Outcome: "not_run"}}}
		if result, ended := r.finished("a"); !ended || !reflect.DeepEqual(result, want) {
			t.Errorf("finished %t %+v, want %+v", ended, result, want)
		}
	})
}

// witness: internal/tools/review_build_take.go | if w.giveUp != nil { → if w.giveUp == nil {
func TestPreviewWatch_RBGiveUp_ABuildThatWaitsForHQFreesItsStage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newPreviewLineRun(t, previewLineBuild(t, hqtest.PreviewQueued, "a", "code"), previewLineBuild(t, hqtest.PreviewQueued, "b", "code"))
		r.unanswered["a"] = 2
		r.watch()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if result, _ := r.finished("b"); len(r.steps("a")) != 1 || result.Outcome != hq.PreviewBuildFailed {
			t.Fatalf("while a waits for HQ: a reported %+v, b finished %+v", r.steps("a"), result)
		}
		time.Sleep(7 * time.Minute)
		synctest.Wait()
		if result, _ := r.finished("a"); result.Outcome != hq.PreviewBuildFailed || result.Parts[0].Phase != "build" {
			t.Errorf("after HQ answered: a finished %+v, want its own result", result)
		}
	})
}

// witness: internal/tools/review_build_run.go | if result.Outcome == hq.PreviewBuildFailed { → if result.Outcome != hq.PreviewBuildUnavailable {
func TestPreviewBuild_RBPassHeld_APassIsReadUnderTheStages(t *testing.T) {
	t.Parallel()
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced %t", replaced), func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			stage := platform.ServiceStack{ID: "stage", Name: "apistage", ProjectID: "project", Status: "ACTIVE", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "version"}}
			versions := []platform.AppVersionEvent{{ID: "version", Status: "ACTIVE"}}
			mock.WithServices([]platform.ServiceStack{stage}).WithServiceAppVersions("stage", versions).
				WithAppVersionEvents([]platform.AppVersionEvent{{ID: "version", Name: "zcp candidate", ServiceStackID: "stage"}})
			healthy := hq.PreviewBuildStep{Part: "apistage", Phase: "health", State: "passed"}
			waiting := false
			var outcome hq.PreviewBuildState
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/finish") {
					var finish hq.PreviewBuildFinish
					if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					outcome = finish.Outcome
					return previewTestAnswer(strings.Replace(hqtest.PreviewFailed, "failed", string(outcome), 1)), nil
				}
				report, reply := previewAnswerProgress(t, req, "build-1")
				if slices.Contains(report.Steps, healthy) && !waiting {
					waiting = true
					return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
				}
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
				waits: &previewWaits{retryAt: func(context.Context, time.Time) error {
					if replaced {
						after := stage
						after.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "other"}
						mock.WithServices([]platform.ServiceStack{after}).WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: "BACKUP"}})
					}
					return nil
				}}}
			run := previewStageRun{d: d, work: &previewWork{}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: "candidate", report: &report}
			binding := previewTestBinding()
			_, err := run.build(t.Context(), []previewBinding{binding}, hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
				Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}})
			want := hq.PreviewBuildPassed
			if replaced {
				want = hq.PreviewBuildUnavailable
			}
			if err != nil || !waiting || outcome != want {
				t.Errorf("waited %t, finished %q, %v; want %s", waiting, outcome, err, want)
			}
		})
	}
}

// witness: internal/tools/review_build_take.go | delay := reviewRetryDelay(w.hq) → delay := reviewRetryDelay(w.hq + w.stage)
func TestPreviewWaits_RBOwnTries_EachCausePaysOnlyForItself(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var waits []time.Duration
		var sent []hq.PreviewBuildProgress
		client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			report, reply := previewAnswerProgress(t, req, "build-1")
			sent = append(sent, report)
			if len(sent) == 1 {
				return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
			}
			return reply, nil
		})
		report := previewReport{hq: client, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
			waits: &previewWaits{retryAt: func(_ context.Context, at time.Time) error {
				waits = append(waits, at.Sub(start))
				return nil
			}}}
		for range 3 {
			if again, err := report.stageWait(t.Context()); err != nil || !again {
				t.Fatalf("stage wait %v, %v", again, err)
			}
		}
		again, err := report.stageWait(t.Context())
		if want := []time.Duration{time.Minute, time.Minute, 5 * time.Minute, 15 * time.Minute}; err != nil || again || !slices.Equal(waits, want) {
			t.Errorf("waits %v, again %t, %v; want HQ's one minute and the stage's own three %v", waits, again, err, want)
		}
	})
}

// witness: internal/tools/review_build_watch.go | job.cancel() → job.next = time.Time{}
func TestPreviewWatch_RBVoid_AStoppedBuildReleasesItsStage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
			Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
		changed := make(chan hq.MateRead, 1)
		state := previewTestState(t, hqtest.PreviewQueued)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		holding := make(chan struct{})
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/api/mate/recipe/mate":
				return previewTestAnswer(hqtest.PreviewTierAbsent), nil
			case strings.HasSuffix(req.URL.Path, "/take"):
				return previewTestAnswer(hqtest.PreviewTaken), nil
			case strings.HasSuffix(req.URL.Path, "/progress"):
				close(holding)
				<-req.Context().Done()
				return nil, req.Context().Err()
			default:
				t.Errorf("a stopped build reached %s", req.URL.Path)
				return nil, errors.New("unexpected request")
			}
		})
		o := previewObserver{read: state.read, deps: func(context.Context) (devGitDeps, bool) { return d, true },
			log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
		changed <- state.read()
		go o.run(ctx, changed, nil)
		synctest.Wait()
		select {
		case <-holding:
		default:
			t.Fatal("build never reached its first stage step")
		}
		if release, err := previewTryLockStages(ctx, d, nil, []previewBinding{previewTestBinding()}); err == nil {
			release()
			t.Fatal("the first build did not hold the stage")
		}
		state = previewTestState(t, "")
		changed <- state.read()
		synctest.Wait()
		release, err := previewTryLockStages(ctx, d, nil, []previewBinding{previewTestBinding()})
		if err != nil {
			t.Fatalf("void did not free the stage: %v", err)
		}
		release()
	})
}

// witness: internal/hq/changes.go | err := c.Once().call.json(ctx, http.MethodPost, previewBuildPath(id, "progress") → err := c.call.json(ctx, http.MethodPost, previewBuildPath(id, "progress")
func TestPreviewWatch_RBHQProgress_TransientProgressSettlesOnTheRetryClock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, partOutcome string
		declineTake       bool
		failedWrites      int
		reportAt          []time.Duration
		outcome           hq.PreviewBuildState
	}{
		{"progress recovers", "failed", false, 1, []time.Duration{0, time.Minute}, hq.PreviewBuildFailed},
		{"Take and progress share the retry budget", "not_run", true, 3, []time.Duration{time.Minute, 6 * time.Minute, 21 * time.Minute}, hq.PreviewBuildUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
					Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
				if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
					t.Fatal(err)
				}
				candidate := previewCandidateName(hq.PreviewBuildAccept, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)
				d.client.(*platform.Mock).WithProjectProcesses([]platform.Process{reviewTestProcess(ops.AppVersionName(candidate), platform.ProcessStatusFailed)}).
					WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed}})
				start := time.Now()
				var first hq.PreviewBuildProgress
				var reportAt []time.Duration
				finished := make(chan hq.PreviewBuildFinish, 1)
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.PreviewTierAbsent), nil
					case "/api/mate/preview-builds/build-1/take":
						if tc.declineTake && time.Since(start) == 0 {
							return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
						}
						return previewTestAnswer(hqtest.PreviewTaken), nil
					case "/api/mate/preview-builds/build-1/progress":
						report, reply := previewAnswerProgress(t, req, "build-1")
						if report.Sequence == 1 {
							if len(reportAt) == 0 {
								first = report
							} else if !reflect.DeepEqual(first, report) {
								t.Errorf("retried progress changed from %+v to %+v", first, report)
							}
							reportAt = append(reportAt, time.Since(start))
							if len(reportAt) <= tc.failedWrites {
								return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
							}
						}
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						var result hq.PreviewBuildFinish
						if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
							return nil, err
						}
						finished <- result
						if result.Outcome == hq.PreviewBuildFailed {
							return previewTestAnswer(hqtest.PreviewFailed), nil
						}
						return previewTestAnswer(hqtest.PreviewUnavailable), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				state := previewTestState(t, hqtest.PreviewQueued)
				reports := make(chan string, 1)
				o := previewObserver{read: state.read, deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) { reports <- line }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan hq.MateRead, 1)
				started <- state.read()
				go o.run(ctx, started, nil)
				select {
				case result := <-finished:
					if result.TakeID != "take-1" || result.Outcome != tc.outcome || len(result.Parts) != 1 || result.Parts[0].Part != "apistage" || result.Parts[0].Outcome != tc.partOutcome {
						t.Errorf("settlement = %+v, want %s with apistage %s", result, tc.outcome, tc.partOutcome)
					}
				case <-time.After(22 * time.Minute):
					select {
					case line := <-reports:
						t.Fatalf("build did not settle on its retry clock: %s", line)
					default:
						t.Fatal("build did not settle on its retry clock")
					}
				}
				synctest.Wait()
				if tc.outcome == hq.PreviewBuildUnavailable {
					select {
					case line := <-reports:
						if !strings.Contains(line, "build-1") || !strings.Contains(line, "hq unavailable") {
							t.Errorf("missing the exhausted progress error in %q", line)
						}
					default:
						t.Error("the exhausted progress error was not journaled")
					}
				}
				if !slices.Equal(reportAt, tc.reportAt) {
					t.Errorf("progress sent at %v, want %v", reportAt, tc.reportAt)
				}
				release, err := previewTryLockStages(ctx, d, nil, []previewBinding{previewTestBinding()})
				if err != nil {
					t.Fatalf("settled build kept its stage: %v", err)
				}
				release()
			})
		})
	}
}

// witness: internal/tools/review_build_run.go | if errors.Is(cause, errPreviewRetriesSpent) { → if !errors.Is(cause, errPreviewRetriesSpent) {
func TestPreviewFinish_RBFinish_ReplaysTheSameResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   int
		failures int
	}{
		{name: "answered"},
		{name: "lost answer", failures: 1},
		{name: "gateway error", status: http.StatusBadGateway, failures: 1},
		{name: "HQ unavailable", status: http.StatusServiceUnavailable, failures: 1},
		{name: "HQ still unavailable", status: http.StatusServiceUnavailable, failures: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead, Outcome: hq.PreviewBuildPassed, BuiltTree: "tree",
					Parts: []hq.PreviewBuildPart{{PreviewStage: previewTestBinding().stage, Outcome: "ok"}}, Snapshot: previewSnapshot([]hq.PreviewBuildService{}, nil)}
				var recorded []byte
				var settled hq.PreviewBuildState
				attempt := 0
				client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					attempt++
					if req.URL.Path != "/api/mate/preview-builds/build-1/finish" {
						t.Errorf("unexpected path %s", req.URL.Path)
					}
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if tc.failures == 4 && attempt == 5 {
						var finish hq.PreviewBuildFinish
						if err := json.Unmarshal(body, &finish); err != nil {
							return nil, err
						}
						if finish.Outcome != hq.PreviewBuildUnavailable || finish.TakeID != result.TakeID || finish.Head != result.Head || finish.Reason == "" {
							t.Errorf("unavailable settlement = %+v", finish)
						}
						settled = finish.Outcome
						return previewTestAnswer(hqtest.PreviewUnavailable), nil
					}
					if recorded == nil {
						recorded = body
					} else if !slices.Equal(recorded, body) {
						t.Errorf("replayed a different Finish: %s versus %s", recorded, body)
					}
					if attempt <= tc.failures {
						if tc.status != 0 {
							return previewTestRefusal(tc.status, hqtest.PreviewHQBusy), nil
						}
						settled = result.Outcome
						return nil, errors.New("the response was lost after the write")
					}
					settled = result.Outcome
					return previewTestAnswer(hqtest.PreviewFinished), nil
				})
				start := time.Now()
				var waits []time.Duration
				report := previewReport{hq: client, buildID: "build-1", waits: &previewWaits{retryAt: func(_ context.Context, at time.Time) error {
					waits = append(waits, at.Sub(start))
					return nil
				}}}
				finished, err := report.complete(t.Context(), result, nil)
				want := hq.PreviewBuildPassed
				if tc.failures == 4 {
					want = hq.PreviewBuildUnavailable
				}
				delays := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
				if err != nil || finished.Outcome != want || settled != want || !slices.Equal(waits, delays[:min(tc.failures, len(delays))]) {
					t.Errorf("Finish settled %q, retries %v, error %v", settled, waits, err)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_run.go | if ctx.Err() != nil || previewFinishBlocked(cause) { → if ctx.Err() != nil || previewFinishBlocked(cause) || !errors.Is(cause, errPreviewRetriesSpent) {
func TestPreviewBuild_RBSettlement_ReportsTheObservedResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, refusal, wantReason, partOutcome string
		want                                   hq.PreviewBuildState
		stopped                                bool
	}{
		{name: "build deploy and probe pass", want: hq.PreviewBuildPassed, partOutcome: "ok"},
		{name: "build progress refused", refusal: "progress", want: hq.PreviewBuildFailed, wantReason: "could not report Preview progress", partOutcome: "unavailable"},
		{name: "passing finish refused", refusal: "finish", want: hq.PreviewBuildFailed, wantReason: "could not finish the Preview build", partOutcome: "ok"},
		{name: "take stopped", stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				mock := d.client.(*platform.Mock)
				mock.WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
				service, err := mock.GetService(t.Context(), "stage")
				if err != nil {
					t.Fatal(err)
				}
				service.Status = platform.ServiceStatusStopped
				service.SubdomainAccess = true
				mock.WithServices([]platform.ServiceStack{*service})
				stage := &previewPublicStage{Mock: mock, service: *service, ports: service.Ports, candidate: "candidate"}
				d.client = stage
				const address = "https://apistage-test.prg1.zerops.app/ready"
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet || req.URL.String() != address {
						return nil, fmt.Errorf("unexpected health request %s %s", req.Method, req.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})
				var steps []hq.PreviewBuildStep
				var finish hq.PreviewBuildFinish
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/preview-builds/build-1/progress":
						next, reply := previewAnswerProgress(t, req, "build-1")
						if next.Sequence == 2 {
							if tc.stopped {
								return previewTestRefusal(http.StatusConflict, hqtest.PreviewEnded), nil
							}
							if tc.refusal == "progress" {
								return previewTestRefusal(http.StatusBadRequest, `{"code":"invalid"}`), nil
							}
						}
						steps = next.Steps
						return reply, nil
					case "/api/mate/preview-builds/build-1/finish":
						var next hq.PreviewBuildFinish
						if err := json.NewDecoder(req.Body).Decode(&next); err != nil {
							return nil, fmt.Errorf("decode Preview finish: %w", err)
						}
						if next.Outcome == hq.PreviewBuildPassed && tc.refusal == "finish" {
							return previewTestRefusal(http.StatusBadRequest, `{"code":"invalid"}`), nil
						}
						finish = next
						if finish.Outcome == hq.PreviewBuildFailed {
							return previewTestAnswer(hqtest.PreviewFailed), nil
						}
						if finish.Outcome == hq.PreviewBuildUnavailable {
							return previewTestAnswer(hqtest.PreviewUnavailable), nil
						}
						return previewTestAnswer(hqtest.PreviewFinished), nil
					default:
						return nil, fmt.Errorf("unexpected HQ request %s", req.URL.Path)
					}
				})
				var journal []string
				report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{},
					last: hq.PreviewBuildProgress{TakeID: "take-1"}, log: func(line string) { journal = append(journal, line) }}
				source := reviewTestSource{yaml: "zerops: [{setup: api, run: {healthCheck: {httpGet: {path: /ready}}}}]"}
				run := previewStageRun{d: d, work: &previewWork{}, deploy: source, repository: "app/code", candidate: "candidate", report: &report}
				binding := previewTestBinding()
				binding.public = true
				result := hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
					Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				settled, err := report.complete(t.Context(), result, runErr)
				if tc.stopped {
					var refused *hq.RefusedError
					if !errors.As(err, &refused) || refused.Reason != "build_ended" || finish.TakeID != "" {
						t.Fatalf("stopped take received a Finish: %+v, error %v", finish, err)
					}
					return
				}
				if err != nil || settled.Outcome != tc.want || finish.Outcome != tc.want || finish.TakeID != "take-1" ||
					finish.Head != hqtest.PreviewHead || len(finish.Parts) != 1 {
					t.Fatalf("HQ received %+v, runner settled as %q, error %v", finish, settled.Outcome, err)
				}
				part := finish.Parts[0]
				active := stage.service.ActiveAppVersion
				if part.PreviewStage != binding.stage || part.Outcome != tc.partOutcome || active == nil || part.AppVersionID != active.ID {
					t.Fatalf("HQ received part %+v for the deployed candidate", part)
				}
				if tc.refusal != "progress" {
					want := []hq.PreviewBuildStep{
						{Part: "apistage", Phase: "build", State: "passed"},
						{Part: "apistage", Phase: "deploy", State: "passed"},
						{Part: "apistage", Phase: "health", State: "passed"},
					}
					if !slices.Equal(steps, want) {
						t.Errorf("HQ recorded steps %+v, want %+v", steps, want)
					}
				}
				if tc.want == hq.PreviewBuildPassed {
					if finish.BuiltTree != reviewTestTree || finish.Snapshot == nil ||
						part.Probe == nil || part.Probe.URL != address || part.Probe.Status == nil || *part.Probe.Status != http.StatusOK {
						t.Fatalf("HQ received a pass without the deployed tree, snapshot or HTTP 200 probe: %+v", finish)
					}
					t.Logf("HQ received the passed build, deploy and HTTP %d probe for %s", *part.Probe.Status, part.AppVersionID)
					return
				}
				logged := slices.ContainsFunc(journal, func(line string) bool {
					return strings.Contains(line, "build-1") && strings.Contains(line, tc.wantReason) && strings.Contains(line, "400 invalid")
				})
				if !logged || !strings.Contains(finish.Reason, tc.wantReason) || finish.BuiltTree != "" || finish.Snapshot != nil || part.Probe != nil {
					t.Fatalf("HQ received failure %+v, journal %q", finish, journal)
				}
				t.Logf("HQ received %q for %s and the journal captured the reporting refusal", finish.Outcome, finish.Reason)
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if action == previewTake && (o.turnHeld() || previewMain(read, build.Repo) == "") { → if action == previewTake && previewMain(read, build.Repo) == "" {
func TestPreviewWatch_RBRelink_ReturnClaimsQueuedBuildsOldestFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		initialDown, withStage bool
	}{
		{"HQ answers again with queued stage builds", true, true},
		{"observer starts with HQ answering", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				if tc.withStage {
					meta := &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
						Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}
					if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
						t.Fatal(err)
					}
				}
				state := previewTestState(t, hqtest.PreviewQueued)
				state.Down = tc.initialDown
				const oldest, newest = "older", "newer"
				state.Mate.PreviewBuilds[0].ID = oldest
				second := state.Mate.PreviewBuilds[0]
				second.ID, second.Number, second.At = newest, 8, "2026-11-28T12:01:00Z"
				state.Mate.PreviewBuilds = append(state.Mate.PreviewBuilds, second)

				releaseOldest := make(chan struct{})
				oldestProgress := make(chan struct{})
				var mu sync.Mutex
				var claimed []string
				const takeRoot = "/api/mate/preview-builds/"
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.PreviewTierAbsent), nil
					case takeRoot + oldest + "/take", takeRoot + newest + "/take":
						id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, takeRoot), "/take")
						if id == oldest {
							select {
							case <-releaseOldest:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						}
						mu.Lock()
						defer mu.Unlock()
						if slices.Contains(claimed, id) {
							t.Errorf("repeated Take of %s", id)
							return previewTestRefusal(http.StatusConflict, hqtest.PreviewAlreadyTaken), nil
						}
						claimed = append(claimed, id)
						receipt := hqtest.PreviewTakenEmpty
						if tc.withStage {
							receipt = hqtest.PreviewTaken
						}
						return previewTestAnswer(strings.NewReplacer("build-1", id, "take-1", "take-"+id).Replace(receipt)), nil
					case takeRoot + oldest + "/progress", takeRoot + newest + "/progress":
						if req.URL.Path == takeRoot+oldest+"/progress" {
							close(oldestProgress)
						}
						<-req.Context().Done()
						return nil, req.Context().Err()
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				changed := make(chan hq.MateRead, 1)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				o := previewObserver{read: state.read, deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) { t.Log(line) }, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed <- state.read()
				go o.run(ctx, changed, nil)
				synctest.Wait()
				if tc.initialDown {
					if len(claimed) != 0 {
						t.Fatalf("claims while offline: %v", claimed)
					}
					state.Down = false
					changed <- state.read()
					synctest.Wait()
				}
				if len(claimed) != 0 {
					t.Fatalf("claimed %v while the oldest Take was pending", claimed)
				}
				close(releaseOldest)
				synctest.Wait()
				if !slices.Equal(claimed, []string{oldest, newest}) {
					t.Fatalf("claims after one wake = %v, want [%s %s]", claimed, oldest, newest)
				}
				if tc.withStage {
					select {
					case <-oldestProgress:
					default:
						t.Fatal("the oldest claimed build did not reach stage progress")
					}
				}

				// A wake before HQ's replacement lands can still read the old queue.
				changed <- state.read()
				synctest.Wait()
				state.Down = true
				changed <- state.read()
				synctest.Wait()
				building := ""
				if tc.withStage {
					first := strings.NewReplacer("build-1", oldest, "take-1", "take-"+oldest).Replace(hqtest.PreviewBuilding)
					second := strings.NewReplacer("build-1", newest, "take-1", "take-"+newest).Replace(hqtest.PreviewBuilding)
					building = first + "," + second
				}
				state = previewTestState(t, building)
				changed <- state.read()
				synctest.Wait()
				if !slices.Equal(claimed, []string{oldest, newest}) {
					t.Errorf("claims after HQ answers a second time = %v, want [%s %s]", claimed, oldest, newest)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if woke && job.state == jobToTake { → if !woke && job.state == jobToTake {
func TestPreviewWatch_RBQueue_NextPassCanTakeAfterAnUnsentJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                            string
		failBeforeTake, overlap, hqBusy bool
	}{
		{name: "HQ's state read fails before Take", failBeforeTake: true},
		{name: "HQ answers again before the unsent job exits", failBeforeTake: true, overlap: true},
		{name: "HQ stops answering after a pre-write failure", hqBusy: true},
		{name: "HQ refuses the Take"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				state := previewTestState(t, hqtest.PreviewQueued)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finishRead := make(chan struct{})
				reads := 0
				read := func() hq.MateRead {
					reads++
					if tc.failBeforeTake && reads == 2 {
						if tc.overlap {
							select {
							case <-finishRead:
							case <-ctx.Done():
							}
							return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
						}
						return hq.MateRead{Kind: hq.MateUnreadable, Cause: errors.New("HQ's state answer is temporarily unreadable")}
					}
					return state.read()
				}
				changed := make(chan hq.MateRead, 1)
				took := false
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/mate/recipe/mate":
						return previewTestAnswer(hqtest.PreviewTierAbsent), nil
					case "/api/mate/preview-builds/build-1/take":
						if !tc.failBeforeTake && !took {
							took = true
							if tc.hqBusy {
								return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
							}
							return previewTestRefusal(http.StatusConflict, hqtest.PreviewEnded), nil
						}
						state = previewTestState(t, "") // HQ passed the empty stage set.
						return previewTestAnswer(hqtest.PreviewTakenEmpty), nil
					default:
						return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
					}
				})
				failed := make(chan struct{}, 1)
				o := previewObserver{read: read, deps: func(context.Context) (devGitDeps, bool) { return d, true },
					log: func(line string) {
						t.Log(line)
						if strings.HasPrefix(line, "read Preview build state") {
							return
						}
						select {
						case failed <- struct{}{}:
						default:
						}
					}, jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone)}
				changed <- read()
				go o.run(ctx, changed, nil)
				synctest.Wait()
				if tc.hqBusy {
					state.Down = true
					changed <- read()
					<-failed
					synctest.Wait()
					state.Down = false
				}
				if len(state.Mate.PreviewBuilds) != 1 {
					t.Fatal("build settled on the first pass")
				}
				changed <- read()
				synctest.Wait()
				if tc.overlap {
					close(finishRead)
					synctest.Wait()
				}
				wantPassed := tc.failBeforeTake || tc.hqBusy
				if passed := len(state.Mate.PreviewBuilds) == 0; passed != wantPassed {
					t.Errorf("the queued build settled on the next pass: %t, want %t", passed, wantPassed)
				}
			})
		})
	}
}

// witness: internal/tools/review_build.go | case state == partUnread && seen == seenAbsent: → case reading && seen == seenAbsent:
func TestPreviewDeploy_RBSubmission_AnUnansweredSubmissionIsNeverRepeated(t *testing.T) {
	t.Parallel()
	for _, alreadySubmitted := range []bool{false, true} {
		t.Run(fmt.Sprint(alreadySubmitted), func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			mock := d.client.(*platform.Mock)
			mock.WithError("BuildAndDeployAppVersion", errors.New("the stage did not answer"))
			client := &previewSubmission{Client: mock}
			d.client = client
			binding := previewTestBinding()
			report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req, "build-1")
				return reply, nil
			}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewStageRun{d: d, work: &previewWork{}, release: func() {}, deploy: reviewTestSource{yaml: "zerops: [{setup: api}]"}, repository: "app/code", candidate: "candidate", report: &report}
			state := partUnread
			if alreadySubmitted {
				state = partSubmitted
			}
			for i := range 2 {
				var part hq.PreviewBuildPart
				var err error
				if part, state, err = previewTestPass(t, &run, binding, state); err != nil || part.Outcome != "unavailable" || state != partSubmitted {
					t.Fatalf("execution %d: %+v, state %d, error %v", i, part, state, err)
				}
			}
			want := 1
			if alreadySubmitted {
				want = 0
			}
			if client.creates != want {
				t.Errorf("candidate creations %d, want %d", client.creates, want)
			}
		})
	}
}

type previewSubmission struct {
	platform.Client
	creates int
}

func (s *previewSubmission) CreateAppVersion(ctx context.Context, id, name string) (string, error) {
	s.creates++
	return s.Client.CreateAppVersion(ctx, id, name)
}

// witness: internal/tools/review_build_watch.go | stateRead = nil → return
func TestReviewWatch_RBWatch_Ended_ContinuesReading(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				first, next := make(chan struct{}), make(chan struct{}, 1)
				calls, reads := 0, 0
				wake := watchMateState(ctx, func(context.Context) (<-chan struct{}, error) {
					calls++
					if calls == 1 {
						return first, nil
					}
					if fail {
						return nil, errors.New("read stopped")
					}
					return next, nil
				}, func(error) {})
				standup := make(chan struct{}, 1)
				draft := previewTestState(t, "")
				read := func() hq.MateRead { reads++; return draft.read() }
				file := mateStateTestFile(t)
				file.name(`"builds":[]`)
				stateRead := make(chan hq.MateRead, 1)
				go shareMateState(ctx, wake, file.named, read, []chan hq.MateRead{stateRead})
				o := previewObserver{read: read}
				go o.run(ctx, stateRead, standup)
				synctest.Wait()
				if reads != 1 {
					t.Fatalf("startup reads %d, want 1", reads)
				}
				file.name(`"builds":["b1"]`)
				close(first)
				synctest.Wait()
				if fail {
					standup <- struct{}{}
					synctest.Wait()
				}
				if reads != 2 {
					t.Fatalf("resumed reads %d, want 2", reads)
				}
				if !fail {
					file.name(`"builds":["b1","b2"]`)
					next <- struct{}{}
					synctest.Wait()
					if reads != 3 {
						t.Errorf("reopened reads %d, want 3", reads)
					}
				}
			})
		})
	}
}

// witness: internal/tools/review_build_watch.go | if err := read.Err(); err != nil { → if err := read.Err(); err != nil && false {
func TestPreviewWatch_RBStateRead_UnreadStateIsJournaled(t *testing.T) {
	t.Parallel()
	state := previewTestState(t, "")
	for _, tc := range []struct {
		name    string
		read    hq.MateRead
		journal string
	}{
		{"HQ unavailable", hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable", Err: errors.New("connection refused")}}, "connection refused"},
		{"undecodable answer", hq.MateRead{Cause: errors.New("decode mate: invalid state")}, "invalid state"},
		{"heard", state.read(), ""},
	} {
		var line string
		o := previewObserver{read: func() hq.MateRead { return tc.read }, log: func(message string) { line = message }}
		o.look(t.Context(), true, tc.read)
		if tc.journal != "" && (!strings.Contains(line, "Preview build state") || !strings.Contains(line, tc.journal)) ||
			tc.journal == "" && line != "" {
			t.Errorf("%s logged %q, want %q", tc.name, line, tc.journal)
		}
	}
}

// witness: internal/hq/self.go | AcceptedHead    *string `json:"acceptedHead"` → AcceptedHead    *string `json:"accepted"`
func TestPreviewState_RBWire_AcceptedHeadAndQueuedBuildAreIndependent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		accepted, builds string
		hasAcceptedHead  bool
	}{
		{"null", "", false},
		{"null", hqtest.PreviewQueued, false},
		{`"` + hqtest.PreviewHead + `"`, "", true},
	} {
		state := previewTestState(t, tc.builds)
		raw := `[{"repo":"code","number":7,"branch":"feature","state":"open","head":"` + hqtest.PreviewHead + `","acceptedHead":` + tc.accepted + `}]`
		if err := json.Unmarshal([]byte(raw), &state.Mate.Changes); err != nil {
			t.Fatal(err)
		}
		current, heard := state.read().Heard()
		if !heard {
			t.Fatal("the test state was not heard")
		}
		if (current.Changes[0].AcceptedHead != nil) != tc.hasAcceptedHead || len(current.PreviewBuilds) != (map[bool]int{false: 0, true: 1})[tc.builds != ""] {
			t.Errorf("state with %s and %s: %+v", tc.accepted, tc.builds, current)
		}
	}
}

// witness: internal/tools/mate_preview.go | meta.HQ == nil || !hasPreviewBuilds(meta.HQ.Repo) → meta.HQ == nil
func TestMatePreviewSet_RBPreviewStages_NamesWhatEachStageRuns(t *testing.T) {
	t.Parallel()
	pair := func(repo string, stages ...string) *workflow.ServiceMeta {
		meta := &workflow.ServiceMeta{Hostname: repo + "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo}}
		for _, stage := range stages {
			meta.Stages = append(meta.Stages, topology.StageRef{Hostname: stage})
		}
		return meta
	}
	runs := func(host, version string) platform.ServiceStack {
		return platform.ServiceStack{ID: host + "-id", Name: host, ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: version, Source: "GIT", Built: true}}
	}
	named := func(repo, part, version string) mate.PreviewStage {
		return mate.PreviewStage{Repo: repo, Part: part, AppVersionID: &version}
	}
	web, api, recipe := pair("web", "awebstage"), pair("api", "workerstage", "apistage"), pair(hq.RecipeRepo, "recipestage")
	unbound := &workflow.ServiceMeta{Hostname: "olddev", Stages: []topology.StageRef{{Hostname: "oldstage"}}}
	services := []platform.ServiceStack{runs("awebstage", "v-web"), runs("workerstage", "v-worker"), runs("apistage", "v-api"),
		runs("recipestage", "v-recipe"), runs("oldstage", "v-old")}
	empty := platform.ServiceStack{Name: "workerstage", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "placeholder", Source: platform.AppVersionSourceNone}}
	for _, tc := range []struct {
		name     string
		metas    []*workflow.ServiceMeta
		services []platform.ServiceStack
		err      error
		inFlight []string
		running  []platform.Process
		want     []mate.PreviewStage
	}{
		{name: "two repositories", metas: []*workflow.ServiceMeta{web, api}, services: services,
			want: []mate.PreviewStage{named("api", "apistage", "v-api"), named("api", "workerstage", "v-worker"), named("web", "awebstage", "v-web")}},
		{name: "a stage without deployed code", metas: []*workflow.ServiceMeta{web, api},
			services: []platform.ServiceStack{runs("apistage", "v-api"), empty, {Name: "awebstage"}},
			want:     []mate.PreviewStage{named("api", "apistage", "v-api")}},
		{name: "a failed service read", metas: []*workflow.ServiceMeta{web, api}, err: errors.New("unanswered"),
			want: []mate.PreviewStage{{Repo: "api", Part: "apistage"}, {Repo: "api", Part: "workerstage"}, {Repo: "web", Part: "awebstage"}}},
		{name: "a build still in flight", metas: []*workflow.ServiceMeta{api}, services: services, inFlight: []string{"apistage"},
			want: []mate.PreviewStage{{Repo: "api", Part: "apistage"}, named("api", "workerstage", "v-worker")}},
		{name: "a build someone else started", metas: []*workflow.ServiceMeta{api}, services: services, running: []platform.Process{
			{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning, ServiceStacks: []platform.ServiceStackRef{{ID: "apistage-id"}}},
			{ID: "ended", ActionName: "stack.deploy", Status: platform.ProcessStatusFinished, ServiceStacks: []platform.ServiceStackRef{{ID: "workerstage-id"}}}},
			want: []mate.PreviewStage{{Repo: "api", Part: "apistage"}, named("api", "workerstage", "v-worker")}},
		{name: "the recipe repository", metas: []*workflow.ServiceMeta{recipe}, services: services, want: []mate.PreviewStage{}},
		{name: "no bound pair", metas: []*workflow.ServiceMeta{unbound}, services: services, want: []mate.PreviewStage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := matePreviewSet(tc.metas, tc.services, tc.running, tc.err, tc.inFlight); got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("set = %s, want %s", previewSetText(got), previewSetText(tc.want))
			}
		})
	}
}

func previewSetText(set []mate.PreviewStage) string {
	var text strings.Builder
	for _, stage := range set {
		version := "unread"
		if stage.AppVersionID != nil {
			version = *stage.AppVersionID
		}
		fmt.Fprintf(&text, "[%s %s %s]", stage.Repo, stage.Part, version)
	}
	return text.String()
}

// previewRunningStage is a stage whose submitted build never ends by itself.
type previewRunningStage struct {
	platform.Client
	stop context.CancelFunc
}

func (s *previewRunningStage) GetProcess(context.Context, string) (*platform.Process, error) {
	s.stop()
	process := reviewTestProcess("zcp candidate", "RUNNING")
	return &process, nil
}

// non-parallel: the publisher finds the status file through the process environment.
// witness: internal/tools/review_build_run.go | defer publish() → publish()
func TestPreviewBuild_RBPreviewSet_StatusNamesWhatTheStageRuns(t *testing.T) {
	var passed []string
	for _, tc := range []struct {
		name           string
		failed, stop   bool
		blocked        bool
		want           string
		wantRunOutcome hq.PreviewBuildState
	}{
		{name: "passed", wantRunOutcome: hq.PreviewBuildPassed},
		{name: "status write failed", blocked: true, wantRunOutcome: hq.PreviewBuildPassed},
		{name: "failed", failed: true, want: "prior", wantRunOutcome: hq.PreviewBuildFailed},
		{name: "stopped after its submit", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "status", "status.json")
			if tc.blocked {
				if err := os.WriteFile(filepath.Join(dir, "status"), []byte("block"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(mate.EnvStatusFile, path)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				d := previewTestDeps(t)
				d.rt.MateEnabled = true
				if err := workflow.WriteServiceMeta(d.stateDir, &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
					Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}); err != nil {
					t.Fatal(err)
				}
				mock := d.client.(*platform.Mock)
				mock.WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"})
				service, err := mock.GetService(ctx, "stage")
				if err != nil {
					t.Fatal(err)
				}
				service.SubdomainAccess = true
				stage := &previewPublicStage{Mock: mock, ports: service.Ports, candidate: "candidate"}
				d.client = stage
				switch {
				case tc.failed:
					service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "prior"}
					mock.WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: "BUILD_FAILED", Build: &platform.BuildInfo{}}}).
						WithProjectProcesses([]platform.Process{reviewTestProcess("zcp candidate", "FAILED")}).
						WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
					d.logFetcher = platform.NewMockLogFetcher()
				case tc.stop:
					service.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "prior"}
					mock.WithProjectProcesses([]platform.Process{reviewTestProcess("zcp candidate", "RUNNING")})
					d.client = &previewRunningStage{Client: mock, stop: cancel}
				default:
					service.Status = platform.ServiceStatusStopped
				}
				mock.WithServices([]platform.ServiceStack{*service})
				stage.service = *service
				d.httpClient = checkLogDoer(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})
				var sent []string
				var finish hq.PreviewBuildFinish
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, fmt.Errorf("read the report: %w", err)
					}
					sent = append(sent, req.URL.Path+" "+string(body))
					req.Body = io.NopCloser(strings.NewReader(string(body)))
					if strings.HasSuffix(req.URL.Path, "/progress") {
						_, reply := previewAnswerProgress(t, req, "build-1")
						return reply, nil
					}
					if err := json.Unmarshal(body, &finish); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finish.Outcome == hq.PreviewBuildFailed {
						return previewTestAnswer(hqtest.PreviewFailed), nil
					}
					return previewTestAnswer(hqtest.PreviewFinished), nil
				})
				report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
				source := reviewTestSource{yaml: "zerops: [{setup: api, run: {healthCheck: {httpGet: {path: /ready}}}}]"}
				run := previewStageRun{d: d, work: &previewWork{}, deploy: source, repository: "app/code", candidate: "candidate", report: &report}
				binding := previewTestBinding()
				binding.public = true
				got, err := run.build(ctx, []previewBinding{binding}, hq.PreviewBuildFinish{TakeID: "take-1", Head: hqtest.PreviewHead,
					Parts: []hq.PreviewBuildPart{{PreviewStage: binding.stage, Outcome: previewNotRun}}})
				if (err != nil) != tc.stop || got.Outcome != tc.wantRunOutcome || finish.Outcome != tc.wantRunOutcome {
					t.Fatalf("the build ended %+v, HQ received %+v, error %v", got, finish, err)
				}
				if tc.blocked {
					if !slices.Equal(sent, passed) {
						t.Fatalf("HQ received %q with the status write failing, %q without", sent, passed)
					}
					return
				}
				if tc.wantRunOutcome == hq.PreviewBuildPassed {
					passed, tc.want = sent, finish.Parts[0].AppVersionID
				}
				status, err := mate.ReadStatus(path)
				if err != nil || status.Preview == nil {
					t.Fatalf("the status file has no Preview set: %+v, %v", status, err)
				}
				want := mate.PreviewStage{Repo: "code", Part: "apistage"}
				if tc.want != "" {
					want.AppVersionID = &tc.want
				}
				if !reflect.DeepEqual(*status.Preview, []mate.PreviewStage{want}) {
					t.Fatalf("the status file names %s, want %s", previewSetText(*status.Preview), previewSetText([]mate.PreviewStage{want}))
				}
			})
		})
	}
}

// witness: internal/tools/mate_preview.go | matePreviewSet(metas, services, processes, err, inFlight) → matePreviewSet(metas, services, processes, nil, inFlight)
func TestMateBoot_RBPreviewBoot_UnreadZeropsLeavesNoEarlierVersion(t *testing.T) {
	t.Parallel()
	stateDir, path := t.TempDir(), filepath.Join(t.TempDir(), "status.json")
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "apistage"}}}); err != nil {
		t.Fatal(err)
	}
	earlier := "earlier"
	if err := mate.UpdatePreview(path, func([]mate.PreviewStage) []mate.PreviewStage {
		return []mate.PreviewStage{{Repo: "code", Part: "apistage", AppVersionID: &earlier}, {Repo: "code", Part: "gonestage", AppVersionID: &earlier}}
	}); err != nil {
		t.Fatal(err)
	}
	live := map[string]string{"ZCP_MATE_ENABLED": "1", "serviceId": "service", "projectId": "project"}
	unanswered, cancel := context.WithCancel(t.Context())
	cancel()
	PublishMatePreviewAtBoot(unanswered, func() func(string) string { return func(key string) string { return live[key] } }, stateDir, path, func(string) {})
	status, err := mate.ReadStatus(path)
	if want := []mate.PreviewStage{{Repo: "code", Part: "apistage"}}; err != nil || status.Preview == nil || !reflect.DeepEqual(*status.Preview, want) {
		t.Fatalf("after boot the status file holds %+v (%v), want %s", status.Preview, err, previewSetText(want))
	}
}
