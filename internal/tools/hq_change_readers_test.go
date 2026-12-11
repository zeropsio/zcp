// Tests for: the readers of a Mate's changes that moved from the pair's
// record to the change ledger (workflow.HQChange) — pool-migrate's work
// branch.
package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestPoolMigrateWorkBranch_TheLedgersOneChangeOfTheRepository: in a Mate the
// work's branch is the one open change the ledger keeps in the dev's
// repository; with several, none names the work, and the dev checkout's own
// branch does.
func TestPoolMigrateWorkBranch_TheLedgersOneChangeOfTheRepository(t *testing.T) {
	t.Parallel()
	meta := &workflow.ServiceMeta{Hostname: "appdev", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "appdev"}}
	census := &ops.PoolMigrateCensus{Trees: []ops.PoolMigrateTree{{Branch: "feat"}}}
	rt := runtime.Info{MateEnabled: true}
	one := []workflow.HQChange{
		{AppID: labApp, Repos: []string{"appdev"}, Number: 7, Branch: "fix-login"},
		{AppID: labApp, Repos: []string{"apidev"}, Number: 2, Branch: "api-work"},
	}
	if got := poolMigrateWorkBranchOf(meta, census, rt, one); got.Branch != "fix-login" || got.Source != poolMigrateWorkFromChange {
		t.Errorf("work branch = %+v, want fix-login from the change", got)
	}
	several := append(slices.Clone(one), workflow.HQChange{AppID: labApp, Repos: []string{"appdev"}, Number: 8, Branch: "add-signup"})
	if got := poolMigrateWorkBranchOf(meta, census, rt, several); got.Branch != "feat" || got.Source != poolMigrateWorkFromCurrent {
		t.Errorf("work branch with several changes = %+v, want the checkout's own feat", got)
	}
}

// TestLearnChangeLanding_ReadsAMissingChangeByTheStatesWindow: a change the
// ledger keeps that a current Mate state no longer lists settled beyond its
// window. A state older than the write leaves the ledger alone.
// witness: internal/tools/hq_change.go | if state.Rev() < c.StateRev { → if state.Rev() <= c.StateRev {
func TestLearnChangeLanding_ReadsAMissingChangeByTheStatesWindow(t *testing.T) {
	t.Parallel()
	app := labApp
	settled := make([]hq.MateChange, 0, 10)
	for i := range 10 {
		settled = append(settled, hq.MateChange{Number: 20 - i, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "appsdev"}}})
	}
	tests := []struct {
		name      string
		state     hq.MateState
		wantWords string // "" nothing said
		wantKept  bool
		writeRev  int64
	}{
		{name: "a state older than the write", state: hq.NewMateState(hq.MateFacts{Rev: 9, AppID: &app, Changes: settled}), writeRev: 10, wantKept: true},
		{name: "settled beyond the list", state: hq.NewMateState(hq.MateFacts{Rev: 10, AppID: &app, Changes: settled}), writeRev: 10, wantWords: "no longer open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			c := workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 2, Branch: "pool-previews", StateRev: tt.writeRev}
			if err := workflow.RecordHQChange(stateDir, c); err != nil {
				t.Fatal(err)
			}

			words := learnChangeLanding(stateDir, c, tt.state, c.Repos[0], repoRoute{})

			if tt.wantWords == "" && words != "" || !strings.Contains(words, tt.wantWords) {
				t.Errorf("said %q, want %q", words, tt.wantWords)
			}
			if strings.Contains(words, "closed without merging") {
				t.Errorf("a change settled out of the window is said closed: %q", words)
			}
			if _, found, err := workflow.ReadHQChange(stateDir, labApp, 2); err != nil || found != tt.wantKept {
				t.Errorf("kept = %v (%v), want %v", found, err, tt.wantKept)
			}
		})
	}
}
