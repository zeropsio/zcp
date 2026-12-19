package tools

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/draft_tier_repair.go | 		return repair → 		return repair && c.Number < 0
func TestTierRepairDue_NPAskedDue_OnlyAnAskedRecipeOnlyClashIsDue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		standing hq.ChangeStanding
		appClash bool
		want     bool
	}{
		{name: "an Accepted version in conflict, its notice taken", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, want: true},
		{name: "an Accepted version in conflict nobody asked about", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict}}},
		{name: "asked, a code repository clashing too", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, appClash: true},
		{name: "asked, a newer handed-over Draft", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady}, Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tierRepairDue(clashedDraft(tc.standing, "a1", "b2", tc.appClash)); got != tc.want {
				t.Errorf("tierRepairDue = %t, want %t", got, tc.want)
			}
		})
	}
}

// The where a turn reads is where zcp first sees a person's ask-mate press,
// so it says the asked recipe repair is due, and an unasked clash is not.
// witness: internal/tools/where.go | repairDue: state != nil && tierRepairDue(*state)}) → repairDue: state == nil && tierRepairDue(hq.MateState{})})
func TestWhere_NPAskedWhere_TheWhereSaysAnAskedRecipeRepairIsDue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, notice string
		want         bool
	}{
		{name: "asked", notice: `,"notice":"taken"`, want: true},
		{name: "unasked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mate := `{"rev":7,"projectId":"project","appId":"app","repos":[],"chief":null,"changes":[` +
				`{"number":12,"repos":[{"repo":"worker","head":"5b69b6e8c6","mergeability":"clean"},{"repo":"group","head":"a2c5e0cb7b","mergeability":"conflict"}],` +
				`"branch":"ticker","state":"open","standing":{"draft":null,"change":{"kind":"conflict"` + tc.notice + `}}}]}`
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example.test",
				ProjectID: "project", Key: "test-key", StatePath: filepath.Join(dir, "state.json"), HTTP: hqtest.StateHQ(mate, nil)}}
			project := platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "Where"})
			_, due, err := WhereAnswerRepairDue(t.Context(), ops.LeaseDeps{Client: project, ProjectID: "project", StateDir: dir},
				rt, nil, time.Now(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if due != tc.want {
				t.Errorf("repair due = %t, want %t", due, tc.want)
			}
		})
	}
}

// A repair another process holds is left to it: the pass of a develop start
// and the one a turn's where started never merge one change twice.
// witness: internal/tools/draft_tier_repair.go | 	release, err := workflow.LockPair(ctx, stateDir, tierRepairLock, wait) → 	release, err := workflow.LockPair(ctx, stateDir, tierRepairLock+"-other", wait)
func TestTierRepair_NPRepairLock_ARepairUnderWayIsLeftToItsHolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	release, err := workflow.LockPair(t.Context(), dir, tierRepairLock, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	lines := lockedTierRepairTurn(t.Context(), hq.Client{}, dir, 0, func() (hq.MateState, error) {
		t.Error("the state was read while another holder repairs")
		return hq.MateState{}, nil
	})
	if len(lines) != 0 {
		t.Errorf("lines = %q, want none", lines)
	}
}
