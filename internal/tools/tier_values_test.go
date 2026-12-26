// Tests for: tools/tier_values.go: a merged Draft's variables are in every
// other Mate before main's code runs there (mate_runs_SENTENCES.md MR-VALUES).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/preview_pass.go | gained: s.svc.IsLive() && s.gained.has(s.svc.Name), → gained: false,
// witness: internal/tools/tier_values.go | mains.String() == v.mains { → mains.String() == "" {
// witness: internal/tools/preview_pass.go | added, err := values.bring( → added, _ := values.bring(
// witness: internal/tools/standup.go | gainingClient{d.batch.client, gainedIn(d.batch.stateDir), slices.Collect(maps.Keys(live))} → gainingClient{d.batch.client, gainedIn(d.batch.stateDir), slices.Collect(maps.Keys(live))[:0]}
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
	}{
		{"main's code not here yet: a secret and a link, then the deploy", tier(secret, link), older, "ACTIVE", nil, 2, 0, true, false},
		{"main's code runs already: one restart for both", tier(secret, link), main, "ACTIVE", nil, 2, 1, false, false},
		{"main's code runs already: a secret of the project alone", tier(secret, ""), main, "ACTIVE", nil, 1, 1, false, false},
		{"main's code runs already: the stand-up of a new part added the secret", tier(secret, "") + "  - hostname: shoppool\n    type: swarm@1\n", main, "ACTIVE", nil, 1, 1, false, true},
		{"a stage that sleeps starts with it", tier("", link), main, "STOPPED", nil, 1, 0, false, false},
		{"nothing lacking", tier("", ""), main, "ACTIVE", nil, 0, 0, false, false},
		{"Zerops refuses the secret: main waits", tier(secret, ""), older, "ACTIVE", errors.New("refused"), 0, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := runsTestService("apistage", 3000, "v-1")
				svc.ProjectID, svc.Status = "project", platform.ReadServiceStatus(tc.status)
				versions := []platform.AppVersionEvent{{ID: "v-1", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + tc.runs}}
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
					standupDeps{batch: batchDeployer{client: mock.WithImportResult(&platform.ImportResult{}), projectID: "project", stateDir: stateDir}}.
						importAbsentParts(t.Context(), standupSource{tierYAML: tc.tier, tier: workflow.MateTier{Pairs: []workflow.MateTierPair{part}}},
							[]*standupPair{{pair: part}}, newStandupProgress(nil))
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
				previewMainsPass(t.Context(), d, read, &values, nil)
				if got := mock.CallCount("RestartService"); reads != 1 || got != tc.wantRestarts {
					t.Errorf("the next read of the same main read the tier %d times and restarted %d times, want once and %d", reads, got, tc.wantRestarts)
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

// gainsAtRestart is a client whose restart of a stage meets the stand-up of
// another giving that one a variable.
type gainsAtRestart struct {
	platform.Client
	stateDir string
}

func (c gainsAtRestart) RestartService(ctx context.Context, id string) (*platform.Process, error) {
	synctest.Wait() // the pass's other stages have ended
	if err := gainedIn(c.stateDir).add([]string{"shopstage"}); err != nil {
		return nil, err
	}
	return c.Client.RestartService(ctx, id)
}

// witness: internal/tools/preview_pass.go | err := gained.drop(stage.svc.Name) → err := os.Remove(gained.path)
// witness: internal/tools/preview_pass.go | err := gained.drop(stage.svc.Name) → err := error(nil)
func TestPreviewPass_MRValuesDuring_AStageThatGainsOneDuringThePassKeepsItsRestart(t *testing.T) {
	t.Parallel()
	main := strings.Repeat("c", 40)
	synctest.Test(t, func(t *testing.T) {
		svc, asleep := runsTestService("apistage", 3000, "v-1"), runsTestService("sleepstage", 3000, "v-2")
		asleep.Status = platform.ReadServiceStatus("STOPPED")
		versions := []platform.AppVersionEvent{{ID: "v-1", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}
		slept := []platform.AppVersionEvent{{ID: "v-2", ServiceStackID: asleep.ID, Status: platform.AppVersionStatusActive.Status(), Name: "zcp " + main}}
		mock := platform.NewMock().WithServices([]platform.ServiceStack{svc, asleep}).WithServiceAppVersions(svc.ID, versions).
			WithServiceAppVersions(asleep.ID, slept).WithAppVersionEvents(append(slices.Clone(versions), slept...)).
			WithProcess(&platform.Process{ID: "proc-restart-" + svc.ID, Status: platform.ProcessStatusFinished})
		meta := runsTestPair("api", "", "")
		meta.Stages = []topology.StageRef{{Hostname: svc.Name, SetupName: "api"}, {Hostname: asleep.Name, SetupName: "api"}}
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		if err := gainedIn(stateDir).add([]string{svc.Name, asleep.Name}); err != nil {
			t.Fatal(err)
		}
		app := "app"
		read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
		d := devGitDeps{client: gainsAtRestart{mock, stateDir}, stateDir: stateDir, httpClient: checkLogDoer(func(*http.Request) (*http.Response, error) {
			return previewTestRefusal(http.StatusNotFound, "{}"), nil
		}), rt: runtime.Info{ProjectID: "project"}}

		lines := keepMainsOnMain(t.Context(), d, read, app, []platform.ServiceStack{svc, asleep}, nil).lines

		if got := mock.CallCount("RestartService"); got != 1 {
			t.Fatalf("%d restarts, want 1 (said %q)", got, lines)
		}
		if gained := gainedIn(stateDir).names(); !slices.Equal(gained, []string{"shopstage"}) {
			t.Errorf("still to be restarted: %q, want shopstage alone", gained)
		}
	})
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
