package tools

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zeropsio/zcp/internal/workflow"
)

// TestGroupRecipePass_RPWaited_TakesTheResultItWaitedFor: an agent that opens
// a session starts develop while zcp's start still runs its recipe pass.
// witness: internal/tools/hq_recipe.go | if ask == recipePassBeside { → if ask == recipePassBeside && ctx == nil {
// witness: internal/tools/hq_recipe.go | if !outcome.unfinished { → if true {
func TestGroupRecipePass_RPWaited_TakesTheResultItWaitedFor(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	tests := []struct {
		name  string
		ask   recipePassAsk
		moved bool // a pair's record moves while the first pass runs
		cut   bool // HQ does not take the first pass's proposal
		reads int32
	}{
		{name: "a develop start", ask: recipePassBeside, reads: 1},
		{name: "a develop start whose pair moved", ask: recipePassBeside, moved: true, reads: 2},
		{name: "a develop start after a pass that proposed nothing", ask: recipePassBeside, cut: true, reads: 2},
		{name: "the agent's own ask", ask: recipePassAsked, reads: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			lab.hq.unbornRecipe()
			lab.snapshotMate(t.Context())
			var reads atomic.Int32
			reading := make(chan struct{})
			waiter := &recipePassTestContext{Context: t.Context(), waited: make(chan struct{})}
			lab.hq.around(func(r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/mate/state" && reads.Add(1) == 1 {
					close(reading)
					<-waiter.waited
					if tt.moved {
						movePairRecord(t, lab.stateDir)
					}
				}
			}, func(*http.Request) {})

			if tt.cut {
				lab.hq.refuseWith(http.StatusConflict, "conflict", reasonBranchInOtherRepo, 1, func(r *http.Request) bool {
					return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes"
				})
			}

			var first, second recipeOutcome
			var passes sync.WaitGroup
			passes.Go(func() {
				first = groupRecipePass(t.Context(), lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas, recipePassUnasked)
			})
			<-reading
			passes.Go(func() {
				second = groupRecipePass(waiter, lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas, tt.ask)
			})
			passes.Wait()

			if first.Created == tt.cut || tt.cut != second.Created {
				t.Fatalf("the first pass = %+v, the waiting one = %+v, want the recipe proposed once", first, second)
			}
			if n := reads.Load(); n != tt.reads {
				t.Errorf("the two passes read the Mate's state %d times, want %d", n, tt.reads)
			}
			if tt.reads == 1 && second.Line != first.Line {
				t.Errorf("the waiting pass says %q, want the other's %q", second.Line, first.Line)
			}
		})
	}
}

// movePairRecord changes one of the pairs' records a recipe is composed from.
func movePairRecord(t *testing.T, stateDir string) {
	t.Helper()
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil || len(metas) == 0 {
		t.Errorf("the pairs' records: %d, %v", len(metas), err)
		return
	}
	metas[0].RemoteURL += "?moved"
	if err := workflow.WriteServiceMeta(stateDir, metas[0]); err != nil {
		t.Error(err)
	}
}
