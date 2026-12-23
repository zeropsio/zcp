package tools

import (
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/workflow_record_deploy.go | if !built { → if built {
func TestRecordDeploy_BWRecord_ReadsTheServicesOwnVersionList(t *testing.T) {
	t.Parallel()
	for status, lands := range map[string]bool{platform.AppVersionStatusActive: true, platform.BuildStatusBuildFailed: false} {
		client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "svc-app", Source: "CLI", Status: status, Sequence: 2, Build: &platform.BuildInfo{}, Created: "2026-01-01T00:00:00Z"}})
		refused := recordDeployBuildStatusGate(t.Context(), client, "proj-1", "app")
		if (refused == nil) != lands {
			t.Errorf("a %s build: refused %v", status, refused)
		}
	}
	if none := recordDeployBuildStatusGate(t.Context(), aiKeyMock(), "proj-1", "app"); none == nil {
		t.Error("a service with no build is recorded as deployed")
	}
}
