package tools

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/pooled_part.go | 		if err == nil && waited.TimedOut { → 		if false {
func TestPooledPlan_PPStill_ADependencyStillCreatingIsNamedNotFailed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := platform.NewMock().WithPushes(make(chan struct{})).
			WithImportResult(&platform.ImportResult{ServiceStacks: []platform.ImportedServiceStack{
				{ID: "s-db", Name: "db", Processes: []platform.Process{{ID: "p-db", ActionName: "stack.create", Status: platform.ProcessStatusPending}}},
			}}).
			WithProcess(&platform.Process{ID: "p-db", Status: platform.ProcessStatusRunning})
		birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1", rtInfo: runtime.Info{ServiceName: "zcp"}}}}
		deps := []workflow.Dependency{{Hostname: "db", Type: "postgresql:single@18", Resolution: workflow.ResolutionCreate}}
		err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("visits")), deps)
		if err == nil {
			t.Fatal("the birth went on while its database was still being created")
		}
		if msg := err.Error(); !strings.Contains(msg, "p-db") || !strings.Contains(msg, "still creating") || strings.Contains(msg, "did not finish") {
			t.Errorf("answer = %v, want db's p-db named as still creating, no failure", err)
		}
	})
}
