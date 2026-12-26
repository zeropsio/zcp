package tools

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// HC-CALLER — a hand-over whose dev pool calls a part its stage has no address
// of is refused before HQ hears it, with the variable to set on the stage.
// witness: internal/tools/handover_preview.go | delete(calls, at.Hostname) → delete(calls, "")
// witness: internal/tools/handover_preview.go | drop(setupCalls(body, at.SetupName, names)) → drop(nil)
// witness: internal/tools/handover_preview.go | drop(setupCalls(before, dev, names)) → drop(setupCalls(before[:0], dev, names))
// witness: internal/tools/handover_preview.go | for _, part := range names.PointsAt(value) { → for _, part := range names.PointsAt(value[:0]) {
// witness: internal/tools/hq_change_description.go | for _, row := range shared { → for _, row := range shared[:0] {
// witness: internal/tools/handover_preview.go | name = "<NAME>" → name += ""
// witness: internal/tools/hq_change_description.go | if err := added.callerRefusal( → if err := held.callerRefusal(
// witness: internal/tools/handover_preview.go | 	case values.unborn: → 	case false:
// witness: internal/tools/hq_change_description.go | case !read.entry && declaresSetup(read.under, setup): → case false:
// witness: internal/tools/hq_change_description.go | case !read.entry && declaresSetup(read.under → case declaresSetup(read.under
// witness: internal/tools/hq_change_description.go | case !read.entry && declaresSetup(before, setup): → case false:
// witness: internal/tools/hq_change_description.go | setup := cmp.Or(dev, at.SetupName) → setup := at.SetupName
// witness: internal/tools/hq_change_description.go | case !read.entry && declaresSetup(before → case declaresSetup(before
// witness: internal/tools/hq_change_description.go | maps.Copy(given.own, stageCalls(body, dev, at, names, given.own)) → _ = maps.Copy[map[string]string, map[string]string]
func TestHandover_HCCaller_ACallTheStageHasNoAddressForIsRefused(t *testing.T) {
	t.Parallel()
	const public = "https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app"
	for _, tt := range []struct {
		name, pool, stage, before string // API_URL of setup webpool, of setup web, and of webpool before the branch
		service, project          string // a variable of webstage's service, of the project
		key, set                  string // the service variable's name, "" for OTHER; the name the refusal says to set, "" for API_URL
		unread, refused           bool
		// born: the Draft adds webstage, so no service of it runs; entry is
		// API_URL in the variables its tier gives it, "" without an entry.
		born  bool
		entry string
		// comes: what brings webstage where this change does not, "main" or the
		// Draft it starts on ("base"); onMain: the recipe's main has its entry.
		comes  string
		onMain bool
		// bare: what comes declares the stage's setup alone, its pool's is this change's.
		bare bool
		way  string // what the refusal of a born stage says to do
	}{
		{name: "nothing gives the stage the address", pool: public, refused: true},
		{name: "a call from a server", pool: "http://apistage:3000", refused: true},
		{name: "a variable of the stage's service names the part", pool: public, service: "https://apistage-2280-3000.prg1.zerops.app"},
		{name: "a variable of the project names it", pool: public, project: public},
		{name: "a variable of the stage names another part", pool: public, service: "http://auth:3000", refused: true},
		{name: "the stage's setup declares the variable's name itself", pool: public, stage: "https://api.example.com", service: public, key: "API_URL", set: "<NAME>", refused: true},
		{name: "the stage's setup names it", pool: "http://auth:3000", stage: "http://auth:3000"},
		{name: "the pool calls its own part", pool: "http://webstage:3000"},
		{name: "the pool calls no part", pool: "http://db:5432"},
		{name: "a call the pool had before the branch", pool: public, before: "http://apistage:3000"},
		{name: "a setup before the branch that did not read", pool: public, unread: true},
		{name: "a stage the Draft adds, whose recipe has no entry of it", pool: public, born: true},
		{name: "a stage the Draft adds, its entry names the part", pool: public, born: true, entry: public},
		{name: "a stage the Draft adds, its entry holds something else there", pool: public, born: true, entry: "https://api.example.com", refused: true, way: "its entry in \"group\" holds one. So take API_URL out of there"},
		{name: "a stage the Draft adds, whose setup declares the variable itself", pool: public, stage: "https://api.example.com", born: true, refused: true, way: "unless setup web declares one of that name in run.envVariables"},
		{name: "a stage main brings, before a recipe of it", pool: public, born: true, comes: "main", refused: true, way: "created once a person merges the change of \"group\" that adds its entry"},
		{name: "a stage main brings, its entry on the recipe's main", pool: public, born: true, comes: "main", onMain: true},
		{name: "a stage the Draft under this one brings", pool: public, born: true, comes: "base", refused: true, way: "it comes with Draft #5, which this one starts on, and"},
		{name: "a stage the Draft under this one brings, its entry on the recipe's main", pool: public, born: true, comes: "base", onMain: true},
		{name: "a stage this change brings, whose own setup main has already", pool: public, born: true, comes: "main", bare: true},
		{name: "a stage this change brings, whose own setup the Draft under it has", pool: public, born: true, comes: "base", bare: true},
		{name: "a call the Draft under this one makes too", pool: public, before: public, born: true, comes: "base"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			for pool, stage := range map[string]string{"webpool": "webstage", "apipool": "apistage", "authpool": "auth"} {
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
					Hostname: pool, DevPool: &workflow.DevPoolRef{}, Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-01T00:00:00Z",
					Stages: []topology.StageRef{{Hostname: stage, SetupName: strings.TrimSuffix(stage, "stage")}},
					HQ:     &workflow.HQRepoRef{AppID: "app-1", Repo: "app"},
				}); err != nil {
					t.Fatal(err)
				}
			}
			yaml := func(pool, stage string) string {
				vars := func(api string) string {
					if api == "" {
						return ""
					}
					return "      envVariables:\n        API_URL: " + api + "\n"
				}
				return "zerops:\n  - setup: webpool\n    run:\n      base: nodejs@22\n" + vars(pool) +
					"      start: zcp-devsup run\n  - setup: web\n    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n" + vars(stage) +
					"      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n"
			}
			came := func() string {
				if tt.bare {
					return strings.Replace(yaml("", tt.stage), "setup: webpool", "setup: other", 1)
				}
				return yaml(tt.before, tt.stage)
			}
			client := platform.NewMock().
				WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "2280.prg1.zerops.app"}).
				WithServices([]platform.ServiceStack{{ID: "svc-webstage", Name: "webstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}}).
				WithServiceEnv("svc-webstage", []platform.ServiceEnvVar{{Key: cmp.Or(tt.key, "OTHER"), Content: tt.service, Type: platform.ServiceEnvUser}}).
				WithProjectEnv([]platform.ProjectEnvVar{{Key: "SHARED", Content: tt.project}})
			stated, way := "webstage", "serviceHostname=\"webstage\" variables=[\""+cmp.Or(tt.set, "API_URL")+"="+tt.pool+"\"] sensitive=false"
			if tt.born {
				client.WithServices(nil)
				stated, way = "apistage", tt.way
			}
			held := handoverCopy{pool: "webpool", repo: "app", branch: "change/7", asked: ops.Affecting{Touched: []string{"app"}, Stated: []hq.PartRef{{Repo: "app", Part: stated}}},
				born: func(context.Context, string, string) (bornStage, error) {
					born := bornStage{entry: tt.onMain}
					if tt.entry != "" {
						born.own = []platform.ServiceEnvVar{{Key: "API_URL", Content: tt.entry}}
					}
					if tt.comes == "base" {
						born.base, born.under = 5, came()
					}
					return born, nil
				},
				status: func(context.Context, int, string) int { return 200 },
				before: func(context.Context, string) (string, error) {
					if tt.unread {
						return "", errors.New("ssh: no answer")
					}
					if tt.born && tt.comes != "main" {
						return "zerops:\n  - setup: other\n", nil
					}
					return came(), nil
				}}
			_, err := handoverDeployChecks(t.Context(), ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: stateDir}, "app-1", "app", "zerops.yaml", yaml(tt.pool, tt.stage), held)
			if !tt.refused {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				return
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, "calls apistage by API_URL") ||
				!strings.Contains(pe.Suggestion, way) {
				t.Fatalf("got %v, want a refusal naming the part, its variable and what sets it on the stage", err)
			}
		})
	}
}
