package tools

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/draft_tier_repair.go | 		return repair → 		return repair && c.Number < 0
// witness: internal/hq/changes.go | return n.Waits(NextWaitBase) || n.Waits(NextWaitBuild) → return n.Waits(NextWaitBuild)
// witness: internal/tools/draft_tier_repair.go | || !recipeClashOnly(c) || c.Next.HoldsBranch() { → || !recipeClashOnly(c) {
func TestTierRepairDue_NPAskedDue_OnlyAnAskedRecipeOnlyClashIsDue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		standing hq.ChangeStanding
		next     string
		appClash bool
		want     bool
	}{
		{name: "an Accepted version in conflict, its notice taken", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, want: true},
		{name: "an Accepted version in conflict HQ did not tell", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict}}},
		{name: "told, a code repository clashing too", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, appClash: true},
		{name: "a handed-over Draft, its notice taken", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "taken"}}, want: true},
		{name: "a told handed-over Draft, a code repository clashing too", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "taken"}}, appClash: true},
		{name: "a told Draft another open change combines", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "taken"}}, next: "wait-base"},
		{name: "a told Draft beside a Rebuild", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "taken"}}, next: "wait-build"},
		{name: "told, a newer handed-over Draft", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady}, Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tierRepairDue(clashedDraftNext(tc.standing, &hq.ChangeNext{Move: tc.next}, "a1", "b2", tc.appClash)); got != tc.want {
				t.Errorf("tierRepairDue = %t, want %t", got, tc.want)
			}
		})
	}
}

// The where a turn reads is where zcp first sees HQ's conflict notice, so it
// says the told recipe repair is due, and a clash HQ did not tell is not.
// witness: internal/tools/where.go | repairDue: state != nil && tierRepairDue(*state), → repairDue: state == nil && tierRepairDue(hq.MateState{}),
// witness: internal/tools/where.go | 	if notices := slices.Concat(g.repairFailed, openAsk → 	if notices := slices.Concat(openAsk
func TestWhere_NPAskedWhere_TheWhereSaysAnAskedRecipeRepairIsDue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, notice, next string
		want               bool
	}{
		{name: "told", notice: `,"notice":"taken"`, next: `,"next":{"who":"mate","move":"merge-main"}`, want: true},
		{name: "told, its notice's turn over", notice: `,"notice":"taken"`, next: `,"next":{"who":["ann"],"move":"review"}`, want: true},
		{name: "not told", next: `,"next":{"who":["ann"],"move":"review"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mate := `{"rev":7,"projectId":"project","appId":"app","repos":[],"chief":null,"changes":[` +
				`{"number":12,"repos":[{"repo":"worker","head":"5b69b6e8c6","mergeability":"clean"},{"repo":"group","head":"a2c5e0cb7b","mergeability":"conflict"}],` +
				`"branch":"ticker","state":"open","standing":{"draft":null,"change":{"kind":"conflict"` + tc.notice + `}}` + tc.next + `}]}`
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example.test",
				ProjectID: "project", Key: "test-key", StatePath: filepath.Join(dir, "state.json"), HTTP: hqtest.StateHQ(mate, nil)}}
			project := platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "Where"})
			if tc.want {
				recordTierRepair(dir, 12, "a2c5e0cb7b", "the merge stopped on tiers.yaml")
			}
			answer, due, err := WhereAnswerRepairDue(t.Context(), ops.LeaseDeps{Client: project, ProjectID: "project", StateDir: dir},
				rt, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if due != tc.want {
				t.Errorf("repair due = %t, want %t", due, tc.want)
			}
			if got := strings.Contains(answer, "failed: the merge stopped on tiers.yaml"); got != tc.want {
				t.Errorf("where names the failed repair = %t, want %t: %q", got, tc.want, answer)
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

// A failed told repair reaches the agent: the where of a later turn reads
// its cause while the recipe branch stands where it failed, and the repair
// that then succeeds forgets it.
// witness: internal/tools/draft_tier_repair.go | 		if tierChoiceAsked(cause) { → 		if false {
// witness: internal/tools/draft_tier_repair.go | 			recordTierRepair(stateDir, c.Number, recipeHead, cause) → 			recordTierRepair(stateDir, c.Number, recipeHead+"x", cause)
// witness: internal/tools/draft_tier_repair.go | 	record("") → 	_ = recipeHead
// witness: internal/tools/draft_tier_repair.go | 		cause := tierRepairFailed(stateDir, c.Number, c.Heads()[hq.RecipeRepo]) → 		cause := ""
func TestTierRepair_NPRepairFailed_AFailedRepairReachesTheNextWhere(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	dir := t.TempDir()
	_, hqc, app, recipe := clashedDraftLab(t, "Adds the site.")
	told := hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}
	id := labApp
	gone := hq.NewMateState(hq.MateFacts{AppID: &id, Changes: []hq.MateChange{{
		Number: 1, State: hq.ChangeOpen, Branch: "gone", Standing: told,
		Repos: []hq.ChangeRepo{{Repo: "app", Head: &app, Mergeability: hq.MergeClean}, {Repo: hq.RecipeRepo, Head: &recipe, Mergeability: hq.MergeConflict}},
	}}})

	draftTierRepairTurn(t.Context(), hqc, gone, dir)
	lines := tierRepairFailures(&gone, dir)
	if len(lines) != 1 || !strings.Contains(lines[0], "gone") || !strings.Contains(lines[0], "Tell the person now") {
		t.Fatalf("the where reads %q, want the failed merge's cause for the person", lines)
	}
	ask := tierChoiceError("gone", []tierDispute{{title: "3 — Stage", TierDispute: bundle.TierDispute{Part: "db", Main: "mode HA", Branch: "no mode"}}}, nil).Error()
	recordTierRepair(dir, 1, recipe, ask)
	if lines := tierRepairFailures(&gone, dir); len(lines) != 1 || !strings.HasSuffix(lines[0], ask) || strings.Contains(lines[0], "yours to change") {
		t.Errorf("the where reads %q, want the person's choice with its call and nothing against it", lines)
	}
	if moved := tierRepairFailed(dir, 1, "0000000"); moved != "" {
		t.Errorf("a branch since moved still reads failed: %q", moved)
	}

	draftTierRepairTurn(t.Context(), hqc, clashedDraft(told, app, recipe, false), dir)
	if left := tierRepairFailed(dir, 1, recipe); left != "" {
		t.Errorf("the repair that succeeded left the failure %q", left)
	}
}
