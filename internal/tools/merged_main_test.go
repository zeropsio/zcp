package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// non-parallel: the release reads the status file named by the process environment.
// witness: internal/tools/hq_lease_completion.go | ; mergedWait && wait { → ; mergedWait && wait && false {
func TestLeaseRelease_LRMergedWait_AMergedChangesCopiesStayUntilMainRunsIt(t *testing.T) {
	const repo, branch, alias = "appdev", "feature", "webpool-1"
	app, head := "app-1", hqtest.PreviewHead
	stage, older := strings.Repeat("d", 40), strings.Repeat("c", 40)
	for _, tc := range []struct {
		name    string
		state   string
		ago     time.Duration
		main    *mate.Run
		acquire bool
		release bool
	}{
		{name: "main's preview not yet in the project", state: hq.ChangeMerged, ago: time.Minute},
		{name: "main's preview building its first version", state: hq.ChangeMerged, ago: time.Minute,
			main: &mate.Run{Slot: mate.RunMain, Repo: repo, Part: "appstage", Host: "appstage", State: mate.RunBuilding}},
		{name: "main's preview running an older main", state: hq.ChangeMerged, ago: time.Minute,
			main: &mate.Run{Slot: mate.RunMain, Repo: repo, Part: "appstage", Host: "appstage", State: mate.RunRunning, Commit: &older}},
		{name: "main's preview running the merge", state: hq.ChangeMerged, ago: time.Minute, release: true,
			main: &mate.Run{Slot: mate.RunMain, Repo: repo, Part: "appstage", Host: "appstage", State: mate.RunRunning, Commit: &stage}},
		{name: "the wait's bound passed", state: hq.ChangeMerged, ago: 31 * time.Minute, release: true},
		{name: "a dropped change waits for nothing", state: hq.ChangeClosed, ago: time.Minute, release: true},
		{name: "an acquire's settlement waits for nothing", state: hq.ChangeMerged, ago: time.Minute, acquire: true, release: true,
			main: &mate.Run{Slot: mate.RunMain, Repo: repo, Part: "appstage", Host: "appstage", State: mate.RunBuilding}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ZCP_MATE_ENABLED", "1")
			statusPath := filepath.Join(dir, "status.json")
			t.Setenv(mate.EnvStatusFile, statusPath)
			if err := mate.UpdateRuns(statusPath, func(*mate.CopyStatus, []mate.Run) []mate.Run {
				if tc.main == nil {
					return []mate.Run{}
				}
				return []mate.Run{*tc.main}
			}); err != nil {
				t.Fatal(err)
			}
			writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
			updated := time.Now().Add(-tc.ago).UTC().Format(time.RFC3339)
			state := hq.MateFacts{Rev: 12, AppID: &app,
				Repos:             []hq.MateRepo{{Name: repo, MainHead: &stage}},
				Changes:           []hq.MateChange{{Number: 1, Branch: branch, State: tc.state, UpdatedAt: updated, Repos: []hq.ChangeRepo{{Repo: repo, Head: &head}}}},
				InventoryBranches: []hq.InventoryBranch{{Repo: repo, Branch: branch, State: tc.state, Head: &head}},
			}
			frame := hq.HeardMateRead(state)
			deps := settlementLeaseDeps(dir, &settlementSSH{checkout: checkoutSSH{head: head, branch: branch, work: "checkout-clean"}})
			release := func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseReleaseGroupAtHead(ctx, deps, repo, branch, head, confirm)
			}
			lines := releaseSettledLeases(t.Context(), dir, frame, func() hq.MateRead { return frame }, release, !tc.acquire)
			records := leaseRecordsLeft(t, dir)
			if (len(records) == 0) != tc.release || (!tc.release && !slices.Equal(records, []string{alias})) {
				t.Fatalf("held = %v, lines = %q, want released: %t", records, lines, tc.release)
			}
			if !tc.release && (len(lines) != 1 || !strings.Contains(lines[0], "keep the Draft's address answering until main's preview runs the merge")) {
				t.Errorf("lines = %q, want the copies said kept until main runs the merge", lines)
			}
		})
	}
}

// witness: internal/tools/mate_runs.go | if unborn && run.State != mate.RunBuilding && run.State != mate.RunFailed { → if unborn {
func TestMateRuns_MRUnborn_AStageWithNoCodeIsSaidOnlyWhileItBuildsOrFailed(t *testing.T) {
	t.Parallel()
	pair := runsTestPair("app", "apppool", "appstage")
	unborn := runsTestService("appstage", 3000, "")
	unborn.ActiveAppVersion = nil
	build := platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "appstage-id"}}}
	address := map[string]string{"appstage-id": "https://appstage-a001-3000.prg1.zerops.app"}
	for _, tc := range []struct {
		name      string
		processes []platform.Process
		failed    bool
		unread    bool
		stored    []mate.Run
		want      string
	}{
		{name: "imported, nothing built yet", want: "[]"},
		{name: "its first version building", processes: []platform.Process{build},
			want: `[{"slot":"main","repo":"app","part":"appstage","setup":"app","host":"appstage","commit":null,"state":"building","serviceId":"appstage-id","listeners":[{"port":3000,"state":"building"}],"pages":{"state":"unknown"}}]`},
		{name: "its first version failed", failed: true,
			want: `[{"slot":"main","repo":"app","part":"appstage","setup":"app","host":"appstage","commit":null,"state":"failed","serviceId":"appstage-id","listeners":[{"port":3000,"state":"failed"}],"pages":{"state":"unknown"}}]`},
		{name: "its failure stays while its versions go unread", unread: true,
			stored: []mate.Run{{Slot: mate.RunMain, Repo: "app", Part: "appstage", Setup: "app", Host: "appstage", State: mate.RunFailed, ServiceID: "appstage-id"}},
			want:   `[{"slot":"main","repo":"app","part":"appstage","setup":"app","host":"appstage","commit":null,"state":"failed","serviceId":"appstage-id","listeners":[{"port":3000,"state":"failed"}],"pages":{"state":"unknown"}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read := mateRunsRead{metas: []*workflow.ServiceMeta{pair}, services: []platform.ServiceStack{unborn}, processes: tc.processes,
				failed: map[string]bool{"appstage-id": tc.failed}, unread: map[string]bool{"appstage-id": tc.unread}, names: map[string]string{}, addresses: address}
			got := mateRunsOf(read, tc.stored)
			if got == nil {
				got = []mate.Run{}
			}
			if !reflect.DeepEqual(runsJSON(t, got), runsJSON(t, json.RawMessage(tc.want))) {
				t.Errorf("runs = %v\nwant %s", runsJSON(t, got), tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_state_again.go | handOver(out, *last) → _ = last
func TestReadAgainOn_MRAgain_AMovedMainHandsTheLastReadOnceMore(t *testing.T) {
	t.Parallel()
	in, again, out := make(chan hq.MateRead), make(chan struct{}), make(chan hq.MateRead, 1)
	go ReadAgainOn(t.Context(), in, again, out)
	again <- struct{}{} // no read yet: nothing to hand
	app := "app-1"
	in <- hq.HeardMateRead(hq.MateFacts{Rev: 7, AppID: &app})
	if first := <-out; first.Err() != nil {
		t.Fatalf("first read: %v", first.Err())
	}
	again <- struct{}{}
	select {
	case read := <-out:
		if got, err := read.App(); err != nil || got == nil || *got != app {
			t.Errorf("handed again: app %v, %v; want the last read's", got, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a moved main handed no read")
	}
	close(in)
	if _, open := <-out; open {
		t.Error("out stays open after in closed")
	}
}

// non-parallel: the pass reads the status file named by the process environment.
// witness: internal/tools/preview_pass.go | if _, wait := mergedMainWaits(read, change, time.Now()); wait { → if false {
func TestPreviewFate_MRMergedKeep_AMergedChangesPreviewsAnswerUntilEveryMainRunsIt(t *testing.T) {
	app, head := "app", hqtest.PreviewHead
	stage := strings.Repeat("d", 40)
	for _, tc := range []struct {
		name string
		main []mate.Run
		want previewFate
	}{
		{name: "main's preview of the part not running yet", want: previewKeep,
			main: []mate.Run{{Slot: mate.RunMain, Repo: "app", Part: "appstage", Host: "appstage", State: mate.RunBuilding}}},
		{name: "the API's main runs the merge, the web's still builds", want: previewKeep,
			main: []mate.Run{{Slot: mate.RunMain, Repo: "app", Part: "apistage", Host: "apistage", State: mate.RunRunning, Commit: &stage},
				{Slot: mate.RunMain, Repo: "app", Part: "appstage", Host: "appstage", State: mate.RunBuilding}}},
		{name: "every main of the repository runs the merge", want: previewDelete,
			main: []mate.Run{{Slot: mate.RunMain, Repo: "app", Part: "apistage", Host: "apistage", State: mate.RunRunning, Commit: &stage},
				{Slot: mate.RunMain, Repo: "app", Part: "appstage", Host: "appstage", State: mate.RunAsleep, Commit: &stage}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statusPath := filepath.Join(t.TempDir(), "status.json")
			t.Setenv(mate.EnvStatusFile, statusPath)
			if err := mate.UpdateRuns(statusPath, func(*mate.CopyStatus, []mate.Run) []mate.Run { return tc.main }); err != nil {
				t.Fatal(err)
			}
			read := hq.HeardMateRead(hq.MateFacts{Rev: 3, AppID: &app,
				Repos: []hq.MateRepo{{Name: "app", MainHead: &stage}},
				Changes: []hq.MateChange{{Number: 15, Branch: "feature", State: hq.ChangeMerged, UpdatedAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
					Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}}}}})
			if got := previewFateOf(read, runsTestMark("apistage", "changed"), true); got != tc.want {
				t.Errorf("fate = %d, want %d", got, tc.want)
			}
		})
	}
}

// non-parallel: the wait reads the status file named by the process environment.
// witness: internal/tools/hq_lease_completion.go | if err != nil || status.Runs == nil { → if err != nil { return time.Time{}, false }; if status.Runs == nil {
func TestMergedMainWaits_MRMergedUnread_UnreadFactsKeepPreviewsUntilTheMergeDeadline(t *testing.T) {
	merged := time.Date(2100, 1, 1, 12, 0, 0, 0, time.UTC)
	change := &hq.MateChange{State: hq.ChangeMerged, UpdatedAt: merged.Format(time.RFC3339), Repos: []hq.ChangeRepo{{Repo: "app"}}}
	known := hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app"}}})
	for _, tc := range []struct {
		name   string
		read   hq.MateRead
		status *mate.Status
	}{
		{name: "before the first status write", read: known},
		{name: "before runs are published", read: known, status: &mate.Status{}},
		{name: "repository missing from the read", read: hq.HeardMateRead(hq.MateFacts{}), status: &mate.Status{Runs: &[]mate.Run{}}},
		{name: "repository read failed", read: hq.MateRead{Kind: hq.MateUnreadable}, status: &mate.Status{Runs: &[]mate.Run{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			t.Setenv(mate.EnvStatusFile, path)
			if tc.status != nil {
				if err := mate.UpdateStatus(path, func(s *mate.Status) { s.Runs = tc.status.Runs }); err != nil {
					t.Fatal(err)
				}
			}
			deadline := merged.Add(30 * time.Minute)
			if until, wait := mergedMainWaits(tc.read, change, merged.Add(time.Minute)); !wait || !until.Equal(deadline) {
				t.Errorf("wait = %t until %v, want true until %v", wait, until, deadline)
			}
			if _, wait := mergedMainWaits(tc.read, change, deadline); wait {
				t.Error("still waiting at the merge deadline")
			}
		})
	}
}
