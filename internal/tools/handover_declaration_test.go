package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// sentence: HC-DECLUNREAD
//
// witness: internal/ops/dev_server_migrate.go | return "", fmt.Errorf("read %s on %s: %w", devsup.DeclarationPath, hostname, err) → return "", nil
// witness: internal/tools/hq_change_description.go | held.unread != nil && held.changes(stage.Hostname, target) → held.unread != nil
// witness: internal/ops/dev_server_migrate.go | "if [ -e "+path+" ]; then cat "+path+"; fi" → "cat "+path
func TestHandover_HCDeclUnread_AnUnreadDeclarationIsNotNone(t *testing.T) {
	t.Parallel()
	const body = "zerops:\n  - setup: web\n    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      start: node server.js\n"
	for _, tt := range []struct {
		name, stated string
		missing      bool // the copy holds no declaration
		refused      bool
	}{
		{name: "a changed part", stated: "webstage", refused: true},
		{name: "a part the hand-over leaves out", stated: "apistage"},
		{name: "a copy with no declaration", stated: "webstage", missing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "webpool", DevPool: &workflow.DevPoolRef{}, Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-01T00:00:00Z",
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}},
				HQ:     &workflow.HQRepoRef{AppID: "app-1", Repo: "web"},
			}); err != nil {
				t.Fatal(err)
			}
			ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
				if tt.missing && strings.HasPrefix(command, "if [ -e ") {
					return nil, nil
				}
				return nil, errors.New("connection reset")
			}}
			services := []platform.ServiceStack{{ID: "svc-webstage", Name: "webstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}}
			deps := ops.LeaseDeps{SSH: ssh, Client: platform.NewMock().WithServices(services), ProjectID: "proj-1", StateDir: stateDir}
			asked := ops.Affecting{Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: tt.stated}}}
			_, err := handoverDeployChecks(t.Context(), deps, "app-1", "web", "zerops.yaml", body,
				readHandoverCopy(t.Context(), deps, "web", 7, descriptionCopy{name: "webpool-1", pool: "webpool"}, asked, nil))
			if (err != nil) != tt.refused || tt.refused && (!strings.Contains(err.Error(), "webstage") || !strings.Contains(err.Error(), "did not read")) {
				t.Fatalf("got %v, want refused %v", err, tt.refused)
			}
		})
	}
}
