package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

func previewImportMock(final string) *platform.Mock {
	reason := "no capacity"
	process := &platform.Process{ID: "imp-1", ActionName: "serviceStackImport", Status: "PENDING"}
	if final == platform.ProcessStatusFailed {
		process.FailReason = &reason
	}
	return platform.NewMock().
		WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{{
			ID: "svc-1", Name: "webc8", Processes: []platform.Process{*process},
		}}}).
		WithProcess(process).
		WithProcessScenario("imp-1", platform.ProcessScenario{InitialStatus: "PENDING", Transitions: []platform.ProcessTransition{
			{AtCall: 2, Status: platform.ProcessStatusRunning}, {AtCall: 3, Status: final},
		}})
}

// witness: internal/ops/preview_service.go | 	return waitPreviewImport(ctx, client, hostname, result.Processes) → 	return nil
func TestPreviewImport_RBImport_ThePreviewIsReadOnceItsImportEnded(t *testing.T) {
	t.Parallel()
	mark := topology.PreviewMark{Number: 8, Part: "webstage", Role: topology.PreviewChanged}

	ended := previewImportMock(platform.ProcessStatusFinished)
	if err := ImportPreviewService(context.Background(), ended, "proj-1", "webc8", "python@3.12", mark, nil, true, 1); err != nil {
		t.Fatalf("an import that ended: %v", err)
	}
	if got, err := ended.GetProcess(context.Background(), "imp-1"); err != nil || got.Status != platform.ProcessStatusFinished {
		t.Fatalf("the import returned before its process ended (next read %v %v)", got, err)
	}

	failed := previewImportMock(platform.ProcessStatusFailed)
	err := ImportPreviewService(context.Background(), failed, "proj-1", "webc8", "python@3.12", mark, nil, true, 1)
	if err == nil || !strings.Contains(err.Error(), "no capacity") || platform.ClassOf(err) != platform.ClassRefused {
		t.Fatalf("a failed import answered %v, want Zerops's refusal with its reason", err)
	}
}
