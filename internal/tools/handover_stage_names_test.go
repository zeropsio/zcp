package tools

import (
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

// HC-STAGENAME — a hand-over whose stage setup calls a part by the name it has
// only in the Mate's project is refused before HQ hears it.
// witness: internal/tools/handover_preview.go | setup, named := bundle.StageNamesInSetup(body, at.SetupName, names) → setup, named := at.SetupName, []string(nil)
// witness: internal/tools/handover_preview.go | return slices.Contains(held, line) → return false && slices.Contains(held, line)
// witness: internal/tools/handover_preview.go | if !c.asked.Changed(hq.PartRef{Repo: c.repo, Part: at.Hostname}) { → if false {
// witness: internal/tools/handover_preview.go | 		way = fmt.Sprintf("Declare the value → 		_ = fmt.Sprintf("Declare the value
// witness: internal/tools/handover_preview.go | return len(names.PointsAt(run[name])) == 0 && → return false && len(names.PointsAt(run[name])) == 0 &&
// witness: internal/ops/bundle/group_reads.go | names.TierTargets(v.value) → names.ServiceReads(v.value)
// witness: internal/ops/bundle/group_reads.go | return GroupPromotedHostname(host) == host → return false && GroupPromotedHostname(host) == host
func TestHandover_HCStageName_ACallOnlyThisProjectAnswersIsRefused(t *testing.T) {
	t.Parallel()
	const own = "http://apistage:3000"
	for _, tt := range []struct {
		name, web, before, stated string // web, before: API_URL of setup web on the branch and before it
		unread, notRunning        bool
		refused                   bool
	}{
		{name: "the part's address on the project network", web: own, refused: true},
		{name: "a reference to the part", web: "http://${apistage_hostname}:3000", refused: true},
		{name: "the part's public address", web: "https://apistage-${zeropsSubdomainHost}-3000.prg1.zerops.app", refused: true},
		{name: "its public address written out", web: "https://apistage-2280-3000.prg1.zerops.app", refused: true},
		{name: "a variable of the stage", web: "${PART_API_URL}"},
		{name: "a part every environment runs under the same name", web: "http://auth:3000"},
		{name: "the part's bare hostname", web: "apistage", refused: true},
		{name: "a line the setup held before the branch", web: own, before: own},
		{name: "a setup before the branch that did not read", web: own, unread: true},
		{name: "a part the hand-over leaves out", web: own, stated: "apistage"},
		{name: "a part the change adds, whose stage does not run yet", web: own, notRunning: true, refused: true},
		{name: "a value of another part no pool's setup gives a new stage", web: "${apistage_TOKEN}", notRunning: true},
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
			yaml := func(api string) string {
				return "zerops:\n  - setup: web\n    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      envVariables:\n        API_URL: " + api +
					"\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n  - setup: webpreview\n    extends: web\n    run:\n      envVariables:\n        FRAME_ANCESTORS: https://mate.zerops.app\n"
			}
			var services []platform.ServiceStack
			if !tt.notRunning {
				services = []platform.ServiceStack{{ID: "svc-webstage", Name: "webstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}}
			}
			asked := ops.Affecting{Touched: []string{"app"}}
			if tt.stated != "" {
				asked.Stated = []hq.PartRef{{Repo: "app", Part: tt.stated}}
			}
			held := handoverCopy{pool: "webpool", repo: "app", asked: asked,
				status: func(context.Context, int, string) int { return 200 },
				before: func(context.Context, string) (string, error) {
					if tt.unread {
						return "", errors.New("ssh: no answer")
					}
					return yaml(tt.before), nil
				}}
			deps := ops.LeaseDeps{Client: platform.NewMock().WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "2280.prg1.zerops.app"}).WithServices(services), ProjectID: "proj-1", StateDir: stateDir}
			_, err := handoverDeployChecks(t.Context(), deps, "app-1", "app", "zerops.yaml", yaml(tt.web), held)
			if !tt.refused {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				return
			}
			way := "serviceHostname=\"webstage\""
			if tt.notRunning {
				way = "in run.envVariables of setup webpool, the dev pool's, and take the line out of setup web"
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, "run.envVariables.API_URL names \"apistage\"") || !strings.Contains(pe.Suggestion, way) {
				t.Fatalf("got %v, want a refusal naming the variable, the part and the stage that holds it instead", err)
			}
		})
	}
}
