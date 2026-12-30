// Tests for: tools/tier_values.go: a merged Draft's variables are in every
// other Mate before main's code runs there (mate_runs_SENTENCES.md MR-VALUES).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/preview_pass.go | gained, err := s.gained.take(s.svc.Name) → gained, err := false, error(nil)
// witness: internal/tools/preview_pass.go | if !born && !at.gained { → if !born {
// witness: internal/tools/preview_pass.go | mainEnded, at.gained && found.seen == seenFailed → mainEnded, at.gained
// witness: internal/tools/tier_values.go | mains.String() != v.mains { → mains.String() != "" {
// witness: internal/tools/preview_pass.go | added, err := values.bring( → added, _ := values.bring(
// witness: internal/tools/tier_gate.go | slices.Collect(maps.Keys(g.live)) → slices.Collect(maps.Keys(g.live))[:0]
func TestPreviewPass_MRValues_MainsVariablesAreThereBeforeMainsCode(t *testing.T) {
	t.Parallel()
	main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
	const secret = "  vault:\n    SHARED: {value: <@generateRandomString(<24>)>, sensitive: true}\n"
	const link = "    vault:\n      API_URL: http://apistage:8080\n"
	tier := func(project, stage string) string {
		return "#zeropsPreprocessor=on\nproject:\n  name: shop\n" + project +
			"services:\n  - hostname: apipool\n    type: swarm@1\n  - hostname: apistage\n    type: nodejs@22\n" + stage
	}
	for _, tc := range []struct {
		name         string
		tier         string
		runs         string
		status       string
		refused      error
		wantSet      int
		wantRestarts int
		wantDeploy   bool
		standup      bool // it adds a new part and the variable first
		// ended is how main's version on the stage ended, runs "" for its first; 0 with none.
		ended platform.VersionWord
	}{
		{"main's code not here yet: a secret and a link, then the deploy", tier(secret, link), older, "ACTIVE", nil, 2, 0, true, false, 0},
		{"main's code runs already: one restart for both", tier(secret, link), main, "ACTIVE", nil, 2, 1, false, false, 0},
		{"main's code runs already: a secret of the project alone", tier(secret, ""), main, "ACTIVE", nil, 1, 1, false, false, 0},
		{"main's code runs already: the stand-up of a new part added the secret", tier(secret, "") + "  - hostname: shoppool\n    type: swarm@1\n", main, "ACTIVE", nil, 1, 1, false, true, 0},
		{"a stage that sleeps starts with it", tier("", link), main, "STOPPED", nil, 1, 0, false, false, 0},
		{"main failed here for the lack of the secret: it is built once more", tier(secret, ""), older, "ACTIVE", nil, 1, 0, true, false, platform.BuildStatusBuildFailed},
		{"main gave way here to another version by hand: that one stays", tier(secret, ""), older, "ACTIVE", nil, 1, 0, false, false, platform.BuildStatusBackup},
		{"main failed here for another reason", tier("", ""), older, "ACTIVE", nil, 0, 0, false, false, platform.BuildStatusBuildFailed},
		{"the stage's first build failed for the lack of the secret", tier(secret, ""), "", "READY_TO_DEPLOY", nil, 1, 0, true, false, platform.BuildStatusBuildFailed},
		{"a stage waiting for its first build is the stand-up's", tier(secret, ""), "", "READY_TO_DEPLOY", nil, 1, 0, false, false, 0},
		{"nothing lacking", tier("", ""), main, "ACTIVE", nil, 0, 0, false, false, 0},
		{"Zerops refuses the secret: main waits", tier(secret, ""), older, "ACTIVE", errors.New("refused"), 0, 0, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := runsTestService("apistage", 3000, "v-1")
				svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus(tc.status)
				versions := []platform.AppVersionEvent{{ID: "v-1", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + tc.runs}}
				if tc.runs == "" {
					svc.ActiveAppVersion, versions = nil, nil
				}
				if tc.ended != 0 {
					versions = append(versions, platform.AppVersionEvent{ID: "v-2", ServiceStackID: svc.ID, Status: tc.ended.Status(), Name: "zcp " + main})
				}
				mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
					WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
					WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).
					WithProcess(&platform.Process{ID: "proc-envset-" + svc.ID, Status: platform.ProcessStatusFinished}).
					WithProcess(&platform.Process{ID: "proc-restart-" + svc.ID, Status: platform.ProcessStatusFinished})
				if tc.refused != nil {
					mock.WithError("CreateProjectEnv", tc.refused)
				}
				meta := runsTestPair("api", "", "")
				meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
					t.Fatal(err)
				}
				group := strings.Repeat("4", 40)
				reads := 0
				d := devGitDeps{client: mock, stateDir: stateDir, httpClient: checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/mate/services" {
						return previewTestAnswer(`{"asks":[]}`), nil
					}
					if req.URL.Path != "/api/mate/recipe/mate" {
						return previewTestRefusal(http.StatusNotFound, "{}"), nil
					}
					reads++
					return previewTestAnswer(`{"state":"present","mainHead":"` + group + `","importYaml":` + mustJSON(t, tc.tier) + `}`), nil
				}), rt: runtime.Info{ProjectID: "project",
					HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
				app := "app"
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &group}}})
				if tc.standup {
					part := workflow.MateTierPair{DevPool: true, Dev: workflow.MateTierRuntime{Hostname: "shoppool"}}
					src := standupSource{tier: workflow.MateTier{Pairs: []workflow.MateTierPair{part}}, gate: &tierGate{client: mock.WithImportResult(&platform.ImportResult{}), project: "project", stateDir: stateDir, yaml: tc.tier, live: bootLive(svc), allowed: map[string]string{"shoppool": "ask"}}}
					if err := src.importAbsentParts(t.Context(), newStandupProgress(nil)); err != nil {
						t.Fatal(err)
					}
					mock.WithProjectEnv([]platform.ProjectEnvVar{{ID: "env-1", Key: "SHARED"}})
				}
				var values tierValues
				lines := previewMainsPass(t.Context(), d, read, &values, nil).lines

				if tc.refused == nil {
					if got := mock.CallCount("CreateProjectEnv") + mock.CallCount("CreateServiceEnvVar"); got != tc.wantSet {
						t.Errorf("%d variables written, want %d (said %q)", got, tc.wantSet, lines)
					}
				} else if !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "main is not deployed to its previews yet") }) {
					t.Errorf("said %q, want why main waits", lines)
				}
				if got := mock.CallCount("RestartService"); got != tc.wantRestarts {
					t.Errorf("%d restarts, want %d (said %q)", got, tc.wantRestarts, lines)
				}
				if got := slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "could not deploy main to apistage") }); got != tc.wantDeploy {
					t.Errorf("a deploy of main %t, want %t (said %q)", got, tc.wantDeploy, lines)
				}
				if tc.refused != nil {
					return
				}
				next := previewMainsPass(t.Context(), d, read, &values, nil).lines
				if got := mock.CallCount("RestartService"); reads != 1 || got != tc.wantRestarts {
					t.Errorf("the next read of the same main read the tier %d times and restarted %d times, want once and %d", reads, got, tc.wantRestarts)
				}
				// HQ refused the build here, so nothing has started with the variable yet.
				if asked := slices.ContainsFunc(next, func(line string) bool { return strings.HasPrefix(line, "could not deploy main") }); tc.ended != 0 && asked != tc.wantDeploy {
					t.Errorf("the next read of the same main asked for its build again %t, want %t: %q", asked, tc.wantDeploy, next)
				}
			})
		})
	}
}

// movedAtBuildsEnd is a client whose stage gives TOKEN from its zerops.yaml
// until main's build ends: Zerops refuses the key till then.
type movedAtBuildsEnd struct {
	*platform.Mock
	ended func()
	runs  bool
	lose  bool
}

func (c *movedAtBuildsEnd) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	if id == "build" && !c.runs {
		c.runs = true
		c.ended()
	}
	return c.Mock.GetProcess(ctx, id)
}

func (c *movedAtBuildsEnd) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	if !c.runs {
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "userDataDuplicateKey", Message: "not unique"}
	}
	return c.Mock.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive)
}

// ListServicesDirect loses the first read once main's build ended with lose.
func (c *movedAtBuildsEnd) ListServicesDirect(ctx context.Context, projectID string) ([]platform.ServiceStack, error) {
	if c.runs && c.lose {
		c.lose = false
		return nil, &platform.PlatformError{Code: platform.ErrNetworkError, Message: "connection reset"}
	}
	return c.Mock.ListServicesDirect(ctx, projectID)
}

// witness: internal/tools/preview_pass.go | 	if len(values.moved) == 0 { → 	if len(values.moved) >= 0 {
// witness: internal/tools/preview_pass.go | restarted := keepMainsOnMain(ctx, d, read, app, services, others) → restarted := mainsEnd{}; _ = others
// witness: internal/ops/import_tier.go | 		if key := pairKey(pair); !holdsKey(done.Added, key) { → 		if key := pairKey(pair); key == "" {
func TestPreviewPass_MRValuesMoved_AVariableMainMovedToTheRecipeIsThereOnceMainRuns(t *testing.T) {
	t.Parallel()
	main, older := strings.Repeat("c", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name string
		env  []platform.ServiceEnvVar
	}{
		{"read while the older version's yaml is mirrored", []platform.ServiceEnvVar{{ID: "yaml", Key: "TOKEN", Content: "old", Type: platform.ServiceEnvUser}}},
		{"read once the build's version is mirrored", []platform.ServiceEnvVar{{ID: "version", Key: "appVersionId", Content: "v-main", Type: platform.ServiceEnvSystem}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := runsTestService("apistage", 3000, "v-old")
				svc.ProjectID = "project"
				svc.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
				versions := []platform.AppVersionEvent{
					{ID: "v-main", ServiceStackID: svc.ID, Status: platform.BuildStatusBuilding.Status(), Name: "zcp " + main},
					{ID: "v-old", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older},
				}
				build := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
					ServiceStacks: []platform.ServiceStackRef{{ID: svc.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: "zcp " + main}}
				mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).WithService(&svc).
					WithServiceEnv(svc.ID, tc.env).WithAppVersionUserData("v-old", []platform.ServiceEnvVar{{Key: "TOKEN", Content: "old"}}).
					WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
					WithProjectProcesses([]platform.Process{build}).
					WithProcess(&platform.Process{ID: "build", Status: platform.ProcessStatusFinished}).
					WithProcess(&platform.Process{ID: "proc-envset-" + svc.ID, Status: platform.ProcessStatusFinished}).
					WithProcess(&platform.Process{ID: "proc-restart-" + svc.ID, Status: platform.ProcessStatusFinished})
				client := &movedAtBuildsEnd{Mock: mock, ended: func() {
					runs, now := svc, slices.Clone(versions)
					runs.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v-main", Source: "GIT", Built: true}
					now[0].Status, now[1].Status = platform.AppVersionStatusActive.Status(), platform.ReadVersionStatus("BACKUP")
					mock.WithServices([]platform.ServiceStack{runs}).WithService(&runs).WithServiceEnv(svc.ID, nil).
						WithServiceAppVersions(svc.ID, now).WithAppVersionEvents(now).WithProjectProcesses(nil)
				}}
				meta := runsTestPair("api", "", "")
				meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
					t.Fatal(err)
				}
				group := strings.Repeat("4", 40)
				tier := "project:\n  name: shop\nservices:\n  - hostname: apistage\n    type: nodejs@22\n    vault:\n      TOKEN: new\n"
				d := devGitDeps{client: client, stateDir: stateDir, httpClient: checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/mate/services" {
						return previewTestAnswer(`{"asks":[]}`), nil
					}
					if req.URL.Path != "/api/mate/recipe/mate" {
						return previewTestRefusal(http.StatusNotFound, "{}"), nil
					}
					return previewTestAnswer(`{"state":"present","mainHead":"` + group + `","importYaml":` + mustJSON(t, tier) + `}`), nil
				}), rt: runtime.Info{ProjectID: "project",
					HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
				app := "app"
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &group}}})
				var values tierValues
				for pass := 1; pass <= 2; pass++ {
					end := previewMainsPass(t.Context(), d, read, &values, nil)
					if set, restarts := mock.CallCount("CreateServiceEnvVar"), mock.CallCount("RestartService"); set != 1 || restarts != 1 {
						t.Errorf("after pass %d TOKEN was written %d times and apistage restarted %d times, want once each (said %q, unread %q)", pass, set, restarts, end.lines, end.unread)
					}
					if !slices.Equal(end.done, []string{svc.Name}) {
						t.Errorf("pass %d brought %q to main, want apistage once", pass, end.done)
					}
				}
			})
		})
	}
}

// Zerops takes no key the running version's zerops.yaml gives before a build
// of the next one, and a write beside that build reaches no container of it: so
// main, which needs the key to become ready, fails once. From then on the key
// is free, though the older version runs on (docs/spec-zerops-env-lifecycle.md
// §2).
//
// witness: internal/tools/tier_values.go | !ended && moved.version == runningVersionID(svc) { → moved.version == runningVersionID(svc) {
// witness: internal/tools/preview_pass.go | if stage.step == mainLeave { → if false {
// witness: internal/ops/import_tier.go | owned = layers.mirrored → owned = layers.yamlOwned
// witness: internal/tools/preview_pass.go | return waits && slices.Contains(end.left, name) → return false && waits
// witness: internal/tools/preview_pass.go | found.seen == seenFailed && !found.status.Cancelled() → found.seen == seenFailed
func TestPreviewPass_MRValuesFailed_MainThatFailedWithoutTheMovedVariableIsBuiltOnceMoreWithIt(t *testing.T) {
	t.Parallel()
	main, older, group := strings.Repeat("c", 40), strings.Repeat("b", 40), strings.Repeat("4", 40)
	for _, tc := range []struct {
		name   string
		failed bool // before this zcp started
		lose   bool // the read of the services once main's build ended
		status platform.VersionStatus
	}{
		{"in the pass that built main", false, false, platform.BuildStatusDeployFailed.Status()},
		{"zcp started anew since", true, false, platform.BuildStatusDeployFailed.Status()},
		{"the read after main's build lost", false, true, platform.BuildStatusDeployFailed.Status()},
		{"stopped by a person", false, false, platform.AppVersionStatusCanceled.Status()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := runsTestService("apistage", 3000, "v-old")
				svc.ProjectID = "project"
				svc.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
				versions := []platform.AppVersionEvent{
					{ID: "v-main", ServiceStackID: svc.ID, Status: platform.BuildStatusBuilding.Status(), Name: "zcp " + main},
					{ID: "v-old", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older},
				}
				build := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
					ServiceStacks: []platform.ServiceStackRef{{ID: svc.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: "zcp " + main}}
				keep := platform.ServiceEnvVar{ID: "keep", Key: "KEEP", Content: "own", Type: platform.ServiceEnvUser}
				mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).WithService(&svc).
					WithServiceEnv(svc.ID, []platform.ServiceEnvVar{keep, {ID: "yaml", Key: "TOKEN", Content: "old", Type: platform.ServiceEnvUser}}).
					WithAppVersionUserData("v-old", []platform.ServiceEnvVar{{Key: "TOKEN", Content: "old"}}).
					WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
					WithProjectProcesses([]platform.Process{build}).
					WithProcess(&platform.Process{ID: "build", Status: platform.ProcessStatusFailed}).
					WithProcess(&platform.Process{ID: "proc-envset-" + svc.ID, Status: platform.ProcessStatusFinished})
				client := &movedAtBuildsEnd{Mock: mock, ended: func() {
					now := slices.Clone(versions)
					now[0].Status = tc.status
					mock.WithServiceEnv(svc.ID, []platform.ServiceEnvVar{keep, {ID: "version", Key: "appVersionId", Content: "v-main", Type: platform.ServiceEnvSystem}}).
						WithServiceAppVersions(svc.ID, now).WithAppVersionEvents(now).WithProjectProcesses(nil)
				}}
				client.lose = tc.lose
				if tc.failed {
					client.runs = true
					client.ended()
				}
				meta := runsTestPair("api", "", "")
				meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
					t.Fatal(err)
				}
				tier := "project:\n  name: shop\nservices:\n  - hostname: apistage\n    type: nodejs@22\n    vault:\n      TOKEN: new\n      KEEP: new\n"
				d := devGitDeps{client: client, stateDir: stateDir, httpClient: checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/mate/services" {
						return previewTestAnswer(`{"asks":[]}`), nil
					}
					if req.URL.Path != "/api/mate/recipe/mate" {
						return previewTestRefusal(http.StatusNotFound, "{}"), nil
					}
					return previewTestAnswer(`{"state":"present","mainHead":"` + group + `","importYaml":` + mustJSON(t, tier) + `}`), nil
				}), rt: runtime.Info{ProjectID: "project",
					HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
				app := "app"
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &group}}})
				var values tierValues
				first := previewMainsPass(t.Context(), d, read, &values, nil)
				second := previewMainsPass(t.Context(), d, read, &values, first.done)
				said := slices.Concat(first.lines, second.lines)
				did := make([]string, 0, len(said))
				for _, line := range said {
					if step, _, _ := strings.Cut(line, " to apistage"); strings.HasPrefix(line, "added ") || strings.HasPrefix(line, "could not deploy") {
						did = append(did, step)
					}
				}
				want := []string{"added the variables TOKEN, which the application's recipe declares,", "could not deploy main"}
				if tc.status.Cancelled() {
					want = want[:1]
				}
				if !slices.Equal(did, want) || mock.CallCount("CreateServiceEnvVar") != 1 {
					t.Errorf("two passes did %q, want %q once: main that failed built once more, over TOKEN (said %q)", did, want, said)
				}
			})
		})
	}
}

// A Merge over the code and the recipe reaches the read one main at a time,
// the code's first: the variable is there before that main is deployed.
//
// witness: internal/tools/tier_values.go | fmt.Fprintf(&mains, "%s %s\n", repo.Name, *repo.MainHead) → if repo.Name == hq.RecipeRepo { mains.WriteString(*repo.MainHead) }
func TestPreviewPass_MRValuesOrder_TheCodesMainHeardBeforeTheRecipes(t *testing.T) {
	t.Parallel()
	older, main := strings.Repeat("b", 40), strings.Repeat("c", 40)
	recipeOlder, recipeMain := strings.Repeat("3", 40), strings.Repeat("4", 40)
	synctest.Test(t, func(t *testing.T) {
		svc := runsTestService("apistage", 3000, "v-1")
		svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus("ACTIVE")
		versions := []platform.AppVersionEvent{{ID: "v-1", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + older}}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).
			WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
			WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
		meta := runsTestPair("api", "", "")
		meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		held, vault := recipeOlder, ""
		d := devGitDeps{client: mock, stateDir: stateDir, httpClient: checkLogDoer(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/mate/services" {
				return previewTestAnswer(`{"asks":[]}`), nil
			}
			if req.URL.Path != "/api/mate/recipe/mate" {
				return previewTestRefusal(http.StatusNotFound, "{}"), nil
			}
			tier := "project:\n  name: shop\n" + vault + "services:\n  - hostname: apistage\n    type: nodejs@22\n"
			return previewTestAnswer(`{"state":"present","mainHead":"` + held + `","importYaml":` + mustJSON(t, tier) + `}`), nil
		}), rt: runtime.Info{ProjectID: "project",
			HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
		app := "app"
		heard := func(code, recipe string) hq.MateRead {
			return hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &code}, {Name: hq.RecipeRepo, MainHead: &recipe}}})
		}
		var values tierValues
		previewMainsPass(t.Context(), d, heard(older, recipeOlder), &values, nil)

		held, vault = recipeMain, "  vault:\n    GREETING: hello\n"
		previewMainsPass(t.Context(), d, heard(main, recipeOlder), &values, nil)
		if got := mock.CallCount("CreateProjectEnv"); got != 1 {
			t.Errorf("%d variables written before main's code, want 1", got)
		}
		previewMainsPass(t.Context(), d, heard(main, recipeMain), &values, nil)
		if set, restarts := mock.CallCount("CreateProjectEnv"), mock.CallCount("RestartService"); set != 1 || restarts != 0 {
			t.Errorf("the recipe's main heard after wrote %d variables and restarted %d times, want 1 and none", set, restarts)
		}
	})
}

// gainsDuring is a client that calls gain once, at one of the moments below.
type gainsDuring struct {
	*platform.Mock
	at   gainMoment
	gain func()
}

type gainMoment uint8

const (
	asItRestarts  gainMoment = iota // the restart is asked for
	asItRestarted                   // the restart ended, and the pass does not know yet
	atItsLook                       // the pass reads which version the stage runs
	beforeStored                    // the value is asked for
	whileStored                     // Zerops took the value and has not stored it
)

func (c *gainsDuring) once() {
	if gain := c.gain; gain != nil {
		c.gain = nil
		gain()
	}
}

func (c *gainsDuring) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	if c.at == atItsLook {
		c.once()
	}
	return c.Mock.GetProjectProcessesDirect(ctx, projectID)
}

func (c *gainsDuring) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := c.Mock.GetProcess(ctx, id)
	if c.at == asItRestarted && strings.HasPrefix(id, "proc-restart-") || c.at == whileStored && id == "proc-projenvset" {
		c.once()
	}
	return process, err
}

func (c *gainsDuring) RestartService(ctx context.Context, id string) (*platform.Process, error) {
	process, err := c.Mock.RestartService(ctx, id)
	if c.at == asItRestarts {
		c.once()
	}
	return process, err
}

func (c *gainsDuring) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	if c.at == beforeStored {
		c.once()
	}
	return c.Mock.CreateProjectEnv(ctx, projectID, key, content, sensitive)
}

// witness: internal/tools/preview_pass.go | more, err = gained.take(stage.svc.Name) → more = false
// witness: internal/tools/preview_pass.go | if s.svc, err = d.client.GetService(ctx, s.svc.ID); err != nil { → if err != nil {
// witness: internal/tools/tier_values.go | err := os.Remove(g.taken(name)); → err := errors.Join(os.Remove(g.taken(name)), os.Remove(g.gained(name)));
func TestPreviewPass_MRValuesDuring_AStageThatGainsOneDuringThePassKeepsItsRestart(t *testing.T) {
	t.Parallel()
	main := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name     string
		owed     []string // before the first pass
		at       gainMoment
		gains    string // "" for none
		woke     bool   // the pass listed the stage while it was stopped
		stages   [3]int // the services each pass finds
		restarts [3]int // after each pass, all of them so far
	}{
		{"another stage, as this one restarts", []string{"apistage", "sleepstage"}, asItRestarts, "shopstage", false, [3]int{2, 3, 3}, [3]int{1, 2, 2}},
		{"the stage itself, while the pass reads what it runs", nil, atItsLook, "apistage", false, [3]int{1, 1, 1}, [3]int{1, 1, 1}},
		{"the stage itself once more, as it restarts", []string{"apistage"}, asItRestarts, "apistage", false, [3]int{2, 3, 3}, [3]int{2, 2, 2}},
		{"the stage itself once more, as its restart ended", []string{"apistage"}, asItRestarted, "apistage", false, [3]int{2, 3, 3}, [3]int{2, 2, 2}},
		{"the stage itself, which started since the pass listed it", []string{"apistage"}, asItRestarts, "", true, [3]int{1, 1, 1}, [3]int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d, client, services, pass := gainingStages(t, main)
				if err := gainedIn(d.stateDir).add(tc.owed); err != nil {
					t.Fatal(err)
				}
				client.at = tc.at
				if tc.gains != "" {
					client.gain = func() {
						if err := gainedIn(d.stateDir).add([]string{tc.gains}); err != nil {
							t.Error(err)
						}
					}
				}
				if tc.woke {
					services = slices.Clone(services)
					services[0].Status = platform.ReadServiceStatus("STOPPED")
				}
				for n, want := range tc.restarts {
					end := pass(services[:tc.stages[n]])
					if got := client.CallCount("RestartService"); got != want {
						t.Errorf("%d restarts after pass %d, want %d (said %q)", got, n+1, want, end.lines)
					}
				}
			})
		})
	}
}

// witness: internal/tools/tier_values.go | 		err = c.gained.add(c.names) → 		err = nil
func TestPreviewPass_MRValuesStored_APassBetweenTheRecordAndTheValueLeavesTheRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, at := range []gainMoment{beforeStored, whileStored} {
			d, client, services, pass := gainingStages(t, strings.Repeat("c", 40))
			client.at, client.gain = at, func() { pass(services) }
			stores := gaining(client, d.stateDir, []string{"apistage"})
			process, err := stores.CreateProjectEnv(t.Context(), "project", "SHARED", "x", true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ops.PollProcess(t.Context(), stores, process.ID, nil); err != nil {
				t.Fatal(err)
			}
			pass(services)
			if got := client.CallCount("RestartService"); got != 2 {
				t.Errorf("a pass at moment %d: %d restarts, want one before the value was stored and one with it", at, got)
			}
		}
	})
}

// witness: internal/tools/preview_pass.go | mainLeave, err, at.gained → mainLeave, err, false
// witness: internal/tools/preview_pass.go | return word != platform.RunStopping && → return svc.IsLive() && word != platform.RunStopping &&
// witness: internal/tools/preview_pass.go | if err = s.follow(ctx, d, at.build); err == nil { → if err = s.follow(ctx, d, at.build); true {
func TestPreviewPass_MRValuesKept_ARestartThatFailedIsMadeByTheNextPass(t *testing.T) {
	t.Parallel()
	refused := platform.NewPlatformError(platform.ErrAPIError, "refused", "")
	failed := &platform.Process{ID: "proc-restart-apistage-id", Status: platform.ProcessStatusFailed}
	as := func(m *platform.Mock, status string) *platform.Mock {
		svc := runsTestService("apistage", 3000, "v-1")
		svc.Status = platform.ReadServiceStatus(status)
		return m.WithService(&svc)
	}
	for _, tc := range []struct {
		name     string
		fail     func(*platform.Mock)
		heal     func(*platform.Mock)
		restarts int
	}{
		{"refused", func(m *platform.Mock) { m.WithError("RestartService", refused) }, func(m *platform.Mock) { m.WithError("RestartService", nil) }, 2},
		{"ended as failed, and so does the stage", func(m *platform.Mock) { as(m, "ACTION_FAILED").WithProcess(failed) }, func(m *platform.Mock) {
			m.WithProcess(&platform.Process{ID: failed.ID, Status: platform.ProcessStatusFinished})
		}, 2},
		{"the stage's read refused", func(m *platform.Mock) { m.WithError("GetService", refused) }, func(m *platform.Mock) { m.WithError("GetService", nil) }, 1},
		{"refused as the stage reloads", func(m *platform.Mock) { as(m, "RELOADING").WithError("RestartService", refused) },
			func(m *platform.Mock) { m.WithService(nil).WithError("RestartService", nil) }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d, client, services, pass := gainingStages(t, strings.Repeat("c", 40))
				if err := gainedIn(d.stateDir).add([]string{"apistage"}); err != nil {
					t.Fatal(err)
				}
				tc.fail(client.Mock)
				if end := pass(services); len(end.lines)+len(end.unread) == 0 {
					t.Error("the pass says nothing of the restart that failed")
				}
				tc.heal(client.Mock)
				for range 2 {
					pass(services)
				}
				if got := client.CallCount("RestartService"); got != tc.restarts {
					t.Errorf("%d restarts asked for, want %d, the last one made", got, tc.restarts)
				}
			})
		})
	}

	asksForMain := func(t *testing.T, status, first string) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			main := strings.Repeat("c", 40)
			d, client, services, pass := gainingStages(t, main)
			of := func(status string) {
				versions := []platform.AppVersionEvent{
					{ID: "v-1", ServiceStackID: "apistage-id", Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + strings.Repeat("a", 40)},
					{ID: "v-9", ServiceStackID: "apistage-id", Status: platform.ReadVersionStatus(status), Name: "zcp " + main},
				}
				client.WithAppVersionEvents(versions).WithServiceAppVersions("apistage-id", versions)
			}
			of(status)
			if status == "BUILDING" {
				build := platform.Process{ID: "proc-build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
					ServiceStacks: []platform.ServiceStackRef{{ID: "apistage-id", Name: "apistage"}}, AppVersion: &platform.ProcessAppVersion{ID: "v-9", Name: "zcp " + main}}
				client.WithProjectProcesses([]platform.Process{build})
				build.Status = platform.ProcessStatusFailed
				client.WithProcess(&build)
			}
			if err := gainedIn(d.stateDir).add([]string{"apistage"}); err != nil {
				t.Fatal(err)
			}
			for n, says := range []string{first, "could not deploy main to apistage"} {
				if end := pass(services[:1]); !strings.Contains(strings.Join(end.lines, "\n"), says) {
					t.Errorf("pass %d said %q, unread %q, want %q", n+1, end.lines, end.unread, says)
				}
				client.WithProjectProcesses(nil)
				of("BUILD_FAILED")
			}
		})
	}
	t.Run("main's build refused on a stage it failed on", func(t *testing.T) {
		t.Parallel()
		asksForMain(t, "BUILD_FAILED", "could not deploy main to apistage")
	})
	t.Run("a build of main under way as the variable came, then failed", func(t *testing.T) {
		t.Parallel()
		asksForMain(t, "BUILDING", "main's deploy proc-build to apistage")
	})
}

// witness: internal/tools/preview_pass.go | err := migrateGained(d.stateDir); err != nil → err := error(nil); err != nil
func TestPreviewPass_MRValuesOlder_ARestartOwedInTheOlderRecordIsKept(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d, client, services, pass := gainingStages(t, strings.Repeat("c", 40))
		if err := os.WriteFile(filepath.Join(d.stateDir, "preview-gained.json"), []byte(`["apistage"]`), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			pass(services)
		}
		if got := client.CallCount("RestartService"); got != 1 {
			t.Errorf("%d restarts for the one owed before the update, want 1", got)
		}
	})
}

// gainingStages is a Mate whose stages apistage and shopstage run main and
// whose sleepstage is stopped on it, with a pass over the stages it is given.
func gainingStages(t *testing.T, main string) (d devGitDeps, client *gainsDuring, services []platform.ServiceStack, pass func([]platform.ServiceStack) mainsEnd) {
	t.Helper()
	services = []platform.ServiceStack{runsTestService("apistage", 3000, "v-1"), runsTestService("sleepstage", 3000, "v-2"), runsTestService("shopstage", 3000, "v-3")}
	services[1].Status = platform.ReadServiceStatus("STOPPED")
	mock := platform.NewMock().WithServices(services).WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
	meta := runsTestPair("api", "", "")
	meta.Stages = nil
	all := make([]platform.AppVersionEvent, 0, len(services))
	for _, svc := range services {
		version := platform.AppVersionEvent{ID: svc.ActiveAppVersion.ID, ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}
		all = append(all, version)
		mock.WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{version}).WithProcess(&platform.Process{ID: "proc-restart-" + svc.ID, Status: platform.ProcessStatusFinished})
		meta.Stages = append(meta.Stages, topology.StageRef{Hostname: svc.Name, SetupName: "api"})
	}
	client = &gainsDuring{Mock: mock.WithAppVersionEvents(all)}
	d = devGitDeps{client: client, stateDir: t.TempDir(), httpClient: checkLogDoer(func(*http.Request) (*http.Response, error) {
		return previewTestRefusal(http.StatusNotFound, "{}"), nil
	}), rt: runtime.Info{ProjectID: "project"}}
	if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	app := "app"
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
	return d, client, services, func(services []platform.ServiceStack) mainsEnd {
		return keepMainsOnMain(t.Context(), d, read, app, services, nil)
	}
}

// mustJSON is text as a JSON string.
func mustJSON(t *testing.T, text string) string {
	t.Helper()
	b, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// refusedOnce is a client whose first write of a service's variable is stored
// nowhere and answers nothing.
type refusedOnce struct {
	*platform.Mock
	asked bool
}

func (c *refusedOnce) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	if !c.asked {
		c.asked = true
		return nil, &platform.PlatformError{Code: platform.ErrNetworkError, Message: "connection reset"}
	}
	return c.Mock.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive)
}

// movedWaiting is a project whose stage apistage runs main, whose zerops.yaml
// still gives KEEP, while TOKEN and KEEP of the tier waited for that version;
// HQ answers the tier as tier.
func movedWaiting(t *testing.T, tier string) (mock *platform.Mock, d devGitDeps, read hq.MateRead, values tierValues) {
	t.Helper()
	main, group := strings.Repeat("c", 40), strings.Repeat("4", 40)
	svc := runsTestService("apistage", 3000, "v-main")
	svc.ProjectID = "project"
	svc.ServiceStackTypeInfo = platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}
	versions := []platform.AppVersionEvent{{ID: "v-main", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}
	mock = platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{svc}).WithService(&svc).
		WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{ID: "yaml", Key: "KEEP", Content: "yaml", Type: platform.ServiceEnvUser}}).
		WithAppVersionUserData("v-main", []platform.ServiceEnvVar{{Key: "KEEP", Content: "yaml"}}).
		WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
		WithProcess(&platform.Process{ID: "proc-envset-" + svc.ID, Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-" + svc.ID, Status: platform.ProcessStatusFinished})
	meta := runsTestPair("api", "", "")
	meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}}
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	d = devGitDeps{client: mock, stateDir: stateDir, httpClient: checkLogDoer(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/mate/services" {
			return previewTestAnswer(`{"asks":[]}`), nil
		}
		if req.URL.Path != "/api/mate/recipe/mate" {
			return previewTestRefusal(http.StatusNotFound, "{}"), nil
		}
		return previewTestAnswer(tier), nil
	}), rt: runtime.Info{ProjectID: "project",
		HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}}}
	app := "app"
	read = hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &group}}})
	return mock, d, read, tierValues{head: strings.Repeat("3", 40),
		tier:  "services:\n  - hostname: apistage\n    type: nodejs@22\n    vault:\n      TOKEN: new\n      KEEP: new\n",
		moved: map[string]movedValues{svc.Name: {version: "v-old", keys: []string{"TOKEN", "KEEP"}}}}
}

// witness: internal/tools/tier_values.go | v.head, v.tier, v.moved = "", "", nil → _ = v.tier
func TestPreviewPass_MRValuesGone_AVariableOfATierTakenAwayIsWrittenNowhere(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock, d, read, values := movedWaiting(t, `{"state":"absent"}`)

		end := previewMainsPass(t.Context(), d, read, &values, nil)

		if set := mock.CallCount("CreateServiceEnvVar"); set != 0 || !slices.Equal(end.done, []string{"apistage"}) {
			t.Errorf("wrote %d variables of a tier main no longer holds, brought %q to main; want none, and apistage (said %q, unread %q)", set, end.done, end.lines, end.unread)
		}
	})
}

// witness: internal/tools/tier_values.go | 	case err != nil: → 	case err != nil && len(done.Waiting) == 0:
// witness: internal/tools/preview_pass.go | return slices.Contains(again, name) → return false && slices.Contains(again, name)
func TestPreviewPass_MRValuesAgain_AMovedVariableWhoseWriteWasLostIsTriedAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock, d, read, values := movedWaiting(t, "")
		d.client = &refusedOnce{Mock: mock}
		values.source = standupSource{appID: "app", head: values.head, tierYAML: values.tier}
		values.mains = "api " + strings.Repeat("c", 40) + "\n" + hq.RecipeRepo + " " + strings.Repeat("4", 40) + "\n"

		end := previewMainsPass(t.Context(), d, read, &values, nil)

		if len(end.done) != 0 || len(end.unread) == 0 || !slices.Equal(values.moved["apistage"].keys, []string{"TOKEN", "KEEP"}) {
			t.Fatalf("after the lost write done %q, unread %q, waiting %q; want apistage asked again with both", end.done, end.unread, values.moved)
		}
		end = previewMainsPass(t.Context(), d, read, &values, end.done)
		if set := mock.CallCount("CreateServiceEnvVar"); set != 1 || !slices.Equal(end.done, []string{"apistage"}) || mock.CallCount("RestartService") == 0 {
			t.Errorf("TOKEN was stored %d times, apistage restarted %d times, brought %q to main; want it stored once and apistage started with it (said %q, unread %q)", set, mock.CallCount("RestartService"), end.done, end.lines, end.unread)
		}
	})
}
