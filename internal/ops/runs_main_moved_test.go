package ops

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
)

// non-parallel: what a moved main tells is one per process.
// witness: internal/ops/lease_mate_status.go | moved = mainRunsMoved(stored, runs) → moved = false
func TestPublishMateRuns_MRMainMoved_EveryPublishThatMovesAMainTellsIt(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "status.json")
	told := 0
	OnRunsMainMoved(func() { told++ })
	t.Cleanup(func() { OnRunsMainMoved(nil) })
	commit := "65541071"
	building := mate.Run{Slot: mate.RunMain, Repo: "app", Part: "appstage", Host: "appstage", State: mate.RunBuilding}
	running := building
	running.State, running.Commit = mate.RunRunning, &commit
	dev := mate.Run{Slot: mate.RunDev, Repo: "app", Part: "appstage", Host: "apppool-1", State: mate.RunRunning}
	for _, step := range []struct {
		name string
		runs []mate.Run
		told int
	}{
		{name: "main's preview starts building", runs: []mate.Run{building}, told: 1},
		{name: "the same main again", runs: []mate.Run{building}, told: 1},
		{name: "a dev copy moves alone", runs: []mate.Run{building, dev}, told: 1},
		{name: "main's preview runs the merge", runs: []mate.Run{running, dev}, told: 2},
	} {
		if err := PublishMateRuns(context.Background(), dir, statusPath, nil, func(context.Context, *mate.CopyStatus, []mate.Run) []mate.Run {
			return step.runs
		}); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if told != step.told {
			t.Errorf("%s: told %d times, want %d", step.name, told, step.told)
		}
	}
}

// non-parallel: the wake is one per process.
// witness: internal/ops/runs_wake.go | if fn := runsMainMoved.Load(); fn != nil { → if fn := runsMainMoved.Load(); false && fn != nil {
func TestWakeRunsReadersAt_MRMergedBound_AWaitsBoundWakesItsJudgeOnce(t *testing.T) {
	slack := runsWakeSlack
	runsWakeSlack = 0
	fired := make(chan struct{}, 4)
	OnRunsMainMoved(func() { fired <- struct{}{} })
	t.Cleanup(func() { OnRunsMainMoved(nil); runsWakeSlack = slack })
	WakeRunsReadersAt(time.Now().Add(time.Hour))
	WakeRunsReadersAt(time.Now().Add(20 * time.Millisecond)) // a sooner bound replaces a later one
	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("a passed bound woke nothing")
	}
	select {
	case <-fired:
		t.Error("the later bound replaced by a sooner one woke too")
	case <-time.After(100 * time.Millisecond):
	}
}
