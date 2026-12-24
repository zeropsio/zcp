package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/lease.go | return s.URL != "" }) { → return s.URL == "" }) {
func TestLeaseAcquireNext_LADraftPort_NamesDraftAndPortsOnlyWithoutPreviewServer(t *testing.T) {
	t.Parallel()
	draft := &ops.LeaseDraft{URL: "https://kanbanpool-a002-4001.prg1.zerops.app", From: 4001, To: 4010}
	next := leaseAcquireNext([]ops.LeaseView{
		{Alias: "kanbanpool-1", Pool: "kanbanpool", DevServers: []topology.DevServerState{}, Draft: draft},
		{Alias: "apipool-2", Pool: "apipool", DevServers: []topology.DevServerState{{Name: "api", Port: 3000, Status: "running", URL: "https://apipool-a002-4002.prg1.zerops.app"}}, Draft: &ops.LeaseDraft{URL: "https://apipool-a002-4002.prg1.zerops.app", From: 4001, To: 4010}},
	}, nil, true)
	want := "kanbanpool-1 runs no preview server yet: start its dev server with zerops_dev_server action=start hostname=\"kanbanpool-1\" on the app's own port (3000, 5173, 8000, ...), never 4001 through 4010 — those are the pool's Draft forwards, and zcp-devsup forwards its Draft address https://kanbanpool-a002-4001.prg1.zerops.app to the server you start."
	if !strings.Contains(next, want) {
		t.Errorf("nextActions lack the Draft port line for the lease without a preview server:\n%s", next)
	}
	if strings.Contains(next, "apipool-2 runs no preview server") {
		t.Errorf("a lease whose preview server answers got the start line:\n%s", next)
	}
}

// witness: internal/tools/lease.go | case inMate && len(views) == 1: → case !inMate && len(views) == 1:
// witness: internal/tools/lease.go | case inMate: → case !inMate:
func TestLeaseAcquireNext_LAReleases_AMateIsToldZcpReleases(t *testing.T) {
	t.Parallel()
	one := []ops.LeaseView{{Alias: "webpool-1", Pool: "webpool"}}
	two := []ops.LeaseView{{Alias: "webpool-1", Pool: "webpool"}, {Alias: "apipool-1", Pool: "apipool"}}
	const byZcp = "accepting build passes, or when the Draft is merged or dropped"
	for _, tc := range []struct {
		name   string
		views  []ops.LeaseView
		inMate bool
		want   bool
	}{
		{"one lease in a Mate", one, true, true},
		{"two leases in a Mate", two, true, true},
		{"one lease elsewhere", one, false, false},
		{"two leases elsewhere", two, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if next := leaseAcquireNext(tc.views, nil, tc.inMate); strings.Contains(next, byZcp) != tc.want {
				t.Errorf("says zcp releases it = %t, want %t:\n%s", !tc.want, tc.want, next)
			}
		})
	}
}

// witness: internal/tools/lease.go | if inMate && (len(views) > 1 || beside) { → if inMate && (len(views) > 1 || beside && len(views) > 1) {
// witness: internal/tools/lease.go | read zerops_knowledge uri=\"zerops://atoms/develop-dev-pool-mate\" → read zerops_knowledge uri=\"zerops://atoms/develop-dev-pool\"
func TestLeaseAcquireNext_LAPartsCall_SaysWhereACallBetweenPartsIsDeclared(t *testing.T) {
	t.Parallel()
	one := []ops.LeaseView{{Alias: "webpool-1", Pool: "webpool"}}
	two := []ops.LeaseView{{Alias: "webpool-1", Pool: "webpool"}, {Alias: "apipool-1", Pool: "apipool"}}
	for _, tc := range []struct {
		name    string
		views   []ops.LeaseView
		rewired []ops.LeaseRewire
		inMate  bool
		want    bool
	}{
		{"one lease in a Mate", one, nil, true, false},
		{"two leases in a Mate", two, nil, true, true},
		{"one lease beside another part's in a Mate", one, []ops.LeaseRewire{{Alias: "apipool-1"}}, true, true},
		{"one lease whose own rewire failed", one, []ops.LeaseRewire{{Alias: "webpool-1", Note: "unread"}}, true, false},
		{"two leases elsewhere", two, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			next := leaseAcquireNext(tc.views, tc.rewired, tc.inMate)
			if got := strings.Contains(next, "its own pool setup's run.envVariables"); got != tc.want {
				t.Errorf("says where a call is declared = %t, want %t:\n%s", got, tc.want, next)
			}
		})
	}
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		t.Fatalf("load atoms: %v", err)
	}
	_, id, _ := strings.Cut(leasePartsCallNext, "zerops://atoms/")
	id, _, _ = strings.Cut(id, "\"")
	if body, _, fetchable := workflow.LookupReferenceAtomBody(corpus, id); !fetchable || !strings.Contains(body, "**A part that calls another.**") {
		t.Errorf("the page %q the line names lacks its section", id)
	}
}
