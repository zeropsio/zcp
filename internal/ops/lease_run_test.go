package ops

import (
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

const failedRunState = "failed"

// witness: internal/ops/lease_run_decide.go | if rec.Request == req.Request { → if rec.Request == req.Replace {
func TestVersionRun_LPRunRequest_OnlyTheNamedRunCanBeReplaced(t *testing.T) {
	t.Parallel()
	starting := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "starting"}}
	running := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "running"}}
	stopped := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "stopped"}}
	failed := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: failedRunState}}
	successor := VersionRunRecord{Request: "req-2", Run: topology.VersionRun{ID: "run-2", Person: "person-1", State: "running"}}
	for _, tc := range []struct {
		name    string
		records []VersionRunRecord
		req     VersionRunRequest
		want    VersionRunDecision
	}{
		{
			name: "first run",
			req:  VersionRunRequest{Person: "person-1", Request: "req-1"},
			want: VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "lost answer while starting",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after start",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after replacement",
			records: []VersionRunRecord{successor, stopped},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after a failed start",
			records: []VersionRunRecord{failed},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "another request while starting",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-1"},
		},
		{
			name:    "another request while running",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-1"},
		},
		{
			name:    "replace the active run",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunReplace, RunID: "run-1"},
		},
		{
			name:    "replace a stale row",
			records: []VersionRunRecord{successor, stopped},
			req:     VersionRunRequest{Person: "person-1", Request: "req-3", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-2"},
		},
		{
			name:    "a new launch after failure",
			records: []VersionRunRecord{failed},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "someone else's run leaves this person's slot open",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-2", Request: "req-2", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "another person cannot replay the request",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-2", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: platform.ErrInvalidUsage},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DecideVersionRun(tc.req, tc.records, nil); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run_decide.go | if occupied >= pool.Capacity { → if occupied > pool.Capacity {
func TestVersionRun_LPRunCapacity_RefusalNamesHoldersInEveryFullPool(t *testing.T) {
	t.Parallel()
	poolA := VersionRunPool{Pool: "webpool", Capacity: 1, Holders: []VersionRunHolder{{Kind: "run", Alias: "webpool-1", RunID: "run-1"}}}
	poolB := VersionRunPool{Pool: "apipool", Capacity: 2, Holders: []VersionRunHolder{
		{Kind: "draft", Alias: "apipool-1", Branch: "draft-1"},
		{Kind: "crew", Alias: "apipool-2", Branch: "crew-1"},
	}}
	active := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "running"}}
	for _, tc := range []struct {
		name    string
		records []VersionRunRecord
		req     VersionRunRequest
		pools   []VersionRunPool
		want    VersionRunDecision
	}{
		{
			name: "two pools with places",
			req:  VersionRunRequest{Person: "person-1", Request: "req-1"},
			pools: []VersionRunPool{
				{Pool: "webpool", Capacity: 1},
				{Pool: "apipool", Capacity: 2, Holders: []VersionRunHolder{{Kind: "draft", Alias: "apipool-1", Branch: "draft-1"}}},
			},
			want: VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "both pools full for a different person",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-2", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "pool_full", Full: []VersionRunPool{poolA, poolB}},
		},
		{
			name:    "retry reads its run even when all places are now held",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "replacing would leave another pool full",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "pool_full", Full: []VersionRunPool{poolB}},
		},
		{
			name:    "one pool has only the predecessor's place",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, {Pool: "apipool", Capacity: 1}},
			want:    VersionRunDecision{Action: VersionRunReplace, RunID: "run-1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DecideVersionRun(tc.req, tc.records, tc.pools); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run_decide.go | if req.StopID != "" && req.StopID != rec.Run.ID || req.StopOrigin != "" && req.StopOrigin != rec.Run.Origin { → if req.StopOrigin != "" && req.StopOrigin != rec.Run.Origin {
func TestVersionRun_LPRunStop_TheAddressedRunIsTheOnlyStopTarget(t *testing.T) {
	t.Parallel()
	old := VersionRunRecord{Run: topology.VersionRun{ID: "run-1", Person: "person-1", Origin: "chat-1", State: "stopped"}}
	successor := VersionRunRecord{Run: topology.VersionRun{ID: "run-2", Person: "person-1", Origin: "chat-1", State: "starting"}}
	other := VersionRunRecord{Run: topology.VersionRun{ID: "run-3", Person: "person-2", Origin: "chat-2", State: "running"}}
	failed := VersionRunRecord{Run: topology.VersionRun{ID: "run-4", Person: "person-3", Origin: "chat-3", State: failedRunState}}
	records := []VersionRunRecord{failed, other, successor, old}
	for _, tc := range []struct {
		name string
		req  VersionRunRequest
		want VersionRunDecision
	}{
		{
			name: "stale row in the successor's chat",
			req:  VersionRunRequest{StopID: "run-1"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name: "stop while starting",
			req:  VersionRunRequest{StopID: "run-2"},
			want: VersionRunDecision{Action: VersionRunStop, RunID: "run-2"},
		},
		{
			name: "an archive stops the run that chat started",
			req:  VersionRunRequest{StopOrigin: "chat-1"},
			want: VersionRunDecision{Action: VersionRunStop, RunID: "run-2"},
		},
		{
			name: "stop a failed run by ID",
			req:  VersionRunRequest{StopID: "run-4"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-4"},
		},
		{
			name: "archive a chat whose run failed",
			req:  VersionRunRequest{StopOrigin: "chat-3"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-4"},
		},
		{
			name: "unknown ID",
			req:  VersionRunRequest{StopID: "run-5"},
			want: VersionRunDecision{Action: VersionRunNoMatch},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DecideVersionRun(tc.req, records, nil)
			if got.Action != tc.want.Action || got.RunID != tc.want.RunID {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run.go | allowed = starting && phase == topology.VersionRunStart → allowed = starting
func TestVersionRun_LPRunPhase_OnlyACompletedStartRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		before, after           topology.VersionRunState
		beforePhase, afterPhase topology.VersionRunPhase
		event                   VersionRunEvent
		ok                      bool
	}{
		{name: "admit", after: "starting", afterPhase: "place", event: VersionRunAdmitted, ok: true},
		{name: "place", before: "starting", beforePhase: "place", after: "starting", afterPhase: "checkout", event: VersionRunPlaced, ok: true},
		{name: "checkout", before: "starting", beforePhase: "checkout", after: "starting", afterPhase: "install", event: VersionRunCheckedOut, ok: true},
		{name: "install", before: "starting", beforePhase: "install", after: "starting", afterPhase: "start", event: VersionRunInstalled, ok: true},
		{name: "start", before: "starting", beforePhase: "start", after: "running", afterPhase: "start", event: VersionRunServersStarted, ok: true},
		{name: "unexpected early start", before: "starting", beforePhase: "install", after: "starting", afterPhase: "install", event: VersionRunServersStarted},
		{name: "failed checkout", before: "starting", beforePhase: "checkout", after: failedRunState, afterPhase: "checkout", event: VersionRunStartFailed, ok: true},
		{name: "stop while placing", before: "starting", beforePhase: "place", after: "stopped", afterPhase: "place", event: VersionRunStopFinished, ok: true},
		{name: "stop a running version", before: "running", beforePhase: "start", after: "stopped", afterPhase: "start", event: VersionRunStopFinished, ok: true},
		{name: "late start result", before: "stopped", beforePhase: "start", after: "stopped", afterPhase: "start", event: VersionRunServersStarted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const reason = "The kept tree could not be read."
			got, ok := AdvanceVersionRun(topology.VersionRun{ID: "run-1", State: tc.before, Phase: tc.beforePhase}, tc.event, reason)
			if ok != tc.ok || got.State != tc.after || got.Phase != tc.afterPhase {
				t.Fatalf("advance = (%s, %s, %t), want (%s, %s, %t)", got.State, got.Phase, ok, tc.after, tc.afterPhase, tc.ok)
			}
			if tc.after == failedRunState && got.Reason != reason {
				t.Fatalf("failed run reason = %q, want %q", got.Reason, reason)
			}
		})
	}
}
