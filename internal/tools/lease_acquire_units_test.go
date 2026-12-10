package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/lease.go | return s.URL != "" }) { → return s.URL == "" }) {
func TestLeaseAcquireNext_LADraftPort_NamesDraftAndPortsOnlyWithoutPreviewServer(t *testing.T) {
	t.Parallel()
	draft := &ops.LeaseDraft{URL: "https://kanbanpool-1f22-4001.prg1.zerops.app", From: 4001, To: 4010}
	next := leaseAcquireNext([]ops.LeaseView{
		{Alias: "kanbanpool-1", Pool: "kanbanpool", DevServers: []topology.DevServerState{}, Draft: draft},
		{Alias: "apipool-2", Pool: "apipool", DevServers: []topology.DevServerState{{Name: "api", Port: 3000, Status: "running", URL: "https://apipool-1f22-4002.prg1.zerops.app"}}, Draft: &ops.LeaseDraft{URL: "https://apipool-1f22-4002.prg1.zerops.app", From: 4001, To: 4010}},
	})
	want := "kanbanpool-1 runs no preview server yet: start its dev server with zerops_dev_server action=start hostname=\"kanbanpool-1\" on the app's own port (3000, 5173, 8000, ...), never 4001 through 4010 — those are the pool's Draft forwards, and zcp-devsup forwards its Draft address https://kanbanpool-1f22-4001.prg1.zerops.app to the server you start."
	if !strings.Contains(next, want) {
		t.Errorf("nextActions lack the Draft port line for the lease without a preview server:\n%s", next)
	}
	if strings.Contains(next, "apipool-2 runs no preview server") {
		t.Errorf("a lease whose preview server answers got the start line:\n%s", next)
	}
}
