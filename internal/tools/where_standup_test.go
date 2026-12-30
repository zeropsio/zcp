package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// writeStandupStatus writes a status file holding st at a fresh path.
func writeStandupStatus(t *testing.T, st mate.StandupStatus) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mate-status.json")
	raw, err := json.Marshal(mate.Status{Standup: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// runningPooledStandup is a pooled stand-up this test process runs.
func runningPooledStandup() mate.StandupStatus {
	self := mate.StandupProcess{PID: os.Getpid(), Start: workflow.CurrentProcessStartTime()}
	return mate.StandupStatus{State: mate.StandupRunning, Phase: mate.PhaseDevelopment, StartedAt: "2026-12-19T23:58:01Z",
		Process: &self, Verdict: &mate.StandupVerdict{Headline: "building"}}
}

// witness: internal/tools/where.go | 		return lease.Pool == pool && slices.Contains(aliases, lease.Alias) → 		return lease.Pool == pool
func TestWhere_WGPoolCopy_CountsOnlyTheConversationsOwnLeases(t *testing.T) {
	t.Parallel()
	pool := workflow.ServiceSnapshot{Hostname: "apppool", DevIsPool: true, HQRepo: "app", Stages: []topology.StageRef{{Hostname: "appstage"}}}
	other := []workflow.LeaseSnapshot{{Alias: "apppool-1", Pool: "apppool", Branch: "feat", State: "held"}}
	for _, tc := range []struct {
		name    string
		leases  *[]workflow.LeaseSnapshot
		aliases []string
		want    int
	}{
		{"no lease", nil, nil, 1},
		{"another conversation's lease", &other, []string{"apppool-2"}, 1},
		{"this conversation's lease", &other, []string{"apppool-1"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := workflow.StateEnvelope{Services: []workflow.ServiceSnapshot{pool}, Leases: tc.leases}
			facts := whereFacts(env, nil, nil, nil, nil, nil, runtime.Info{}, tc.aliases, time.Time{}, nil, nil, nil)
			if len(facts.Uncopied) != tc.want || (tc.want == 1 && facts.Uncopied[0].Pool != "apppool") {
				t.Errorf("uncopied = %+v, want %d of apppool", facts.Uncopied, tc.want)
			}
		})
	}
}

// witness: internal/tools/standup_status.go | st.Verdict != nil && st.Phase != mate.PhaseStage → st.Phase != mate.PhaseStage
// witness: internal/tools/standup_status.go | st.Phase != mate.PhaseStage && st.EndedAt == "" → st.EndedAt == ""
// witness: internal/tools/standup_status.go | st.Process != nil && workflow.ProcessAlive(st.Process.PID, st.Process.Start) → st.Process != nil
// witness: internal/tools/where.go | if !rt.MateEnabled || err != nil || !pooledStandupRunning → if err != nil || !pooledStandupRunning
// witness: internal/tools/standup_status.go | return r.State == mate.RowBuilding → return true
func TestWhere_WGStandup_ReadsOnlyALivePooledStandup(t *testing.T) {
	t.Parallel()
	running := runningPooledStandup()
	classic := running
	classic.Verdict = nil
	awaiting := running
	awaiting.Phase = mate.PhaseStage
	resumed := running
	resumed.CallStartedAt = "2026-12-20T00:20:00Z"
	gone := running
	gone.Process = &mate.StandupProcess{PID: os.Getpid(), Start: "not this process"}
	done := running
	done.State = mate.StandupDone
	rows := func(states ...mate.StandupRowState) mate.StandupStatus {
		st := running
		st.Verdict = &mate.StandupVerdict{}
		for _, state := range states {
			st.Verdict.Rows = append(st.Verdict.Rows, mate.StandupRow{Kind: mate.RowPool, State: state})
		}
		return st
	}
	mateOn := runtime.Info{MateEnabled: true}
	for _, tc := range []struct {
		name string
		st   mate.StandupStatus
		rt   runtime.Info
		want string
	}{
		{"running", running, mateOn, "2026-12-19T23:58:01Z"},
		{"a later call goes on with it", resumed, mateOn, "2026-12-20T00:20:00Z"},
		{"outside a Mate", running, runtime.Info{}, ""},
		{"no pooled verdict", classic, mateOn, ""},
		{"waiting for the stage call", awaiting, mateOn, ""},
		{"its process gone", gone, mateOn, ""},
		{"done", done, mateOn, ""},
		{"a part still builds", rows(mate.RowFailed, mate.RowBuilding), mateOn, "2026-12-19T23:58:01Z"},
		{"only another part's failure", rows(mate.RowFailed), mateOn, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := whereStandupSince(tc.rt, writeStandupStatus(t, tc.st)); got != tc.want {
				t.Errorf("stand-up since = %q, want %q", got, tc.want)
			}
		})
	}
	if got := whereStandupSince(mateOn, filepath.Join(t.TempDir(), "absent.json")); got != "" {
		t.Errorf("an absent status file reads %q, want none", got)
	}
}

// witness: internal/tools/standup_status.go | if !pooledStandupRunning(status.Standup) { → if false {
// witness: internal/tools/standup_status.go | if !time.Now().Before(deadline) { → if time.Now().Before(deadline.Add(-time.Hour)) {
func TestAcquire_LAStandupWait_WaitsForTheRunningStandup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := writeStandupStatus(t, runningPooledStandup())
		ended := make(chan error, 1)
		go func() { ended <- awaitPooledStandup(t.Context(), path, 10*time.Minute, 2*time.Second) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-ended:
			t.Fatalf("the wait ended while the stand-up runs: %v", err)
		default:
		}
		if err := mate.UpdateStandup(path, func(s *mate.StandupStatus) { s.State = mate.StandupDone }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case err := <-ended:
			if err != nil {
				t.Fatalf("the wait after the stand-up ended = %v, want none", err)
			}
		default:
			t.Fatal("the wait goes on after the stand-up ended")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		resumed := runningPooledStandup()
		resumed.CallStartedAt = "2026-12-20T00:20:00Z"
		path := writeStandupStatus(t, resumed)
		if line := runningStandupLine(path, "Send it again"); !strings.Contains(line, "started at 2026-12-20T00:20:00Z") || !strings.Contains(line, ". Send it again once") || strings.Contains(line, "zerops_standup") {
			t.Errorf("a second run is told %q", line)
		}
		resumed.State = mate.StandupFailed
		if line := runningStandupLine(writeStandupStatus(t, resumed), "Send it again"); strings.Contains(line, "started at") || !strings.Contains(line, "Send it again in a moment") {
			t.Errorf("a call beside a check that builds nothing is told %q", line)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		err := awaitPooledStandup(ctx, path, 10*time.Minute, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "2026-12-20T00:20:00Z") {
			t.Fatalf("at the bound = %v, want a refusal naming the running call's start", err)
		}
	})
}
