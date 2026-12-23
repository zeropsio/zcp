package tools

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// TestGroupRecipeAtStart_RPOneRead_OneStateReadPerPass: zcp's start in a Mate
// reads the Mate's state once, whether it proposes or a person declined.
// witness: internal/tools/hq_recipe.go | return groupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, recipePassUnasked).Line → if hqc, linked := openHQ(httpClient, rt); linked { hqc.ReadMate(hq.MatePartChanges) }; return groupRecipePass(ctx, client, httpClient, rt, stateDir, schemas, recipePassUnasked).Line
func TestGroupRecipeAtStart_RPOneRead_OneStateReadPerPass(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	tests := []struct {
		name     string
		declined bool
	}{
		{name: "never proposed"},
		{name: "a person closed it unmerged", declined: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			lab.hq.unbornRecipe()
			if tt.declined {
				if first := lab.proposeRecipe(lab.mock); !first.Created {
					t.Fatalf("first pass: %+v", first)
				}
				lab.hq.closeChange(hq.RecipeRepo, 1)
			}
			lab.snapshotMate(t.Context())
			var reads atomic.Int32
			lab.hq.mu.Lock()
			lab.hq.before = func(r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/mate/state" {
					reads.Add(1)
				}
			}
			lab.hq.mu.Unlock()

			GroupRecipeAtStart(t.Context(), lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)

			if n := reads.Load(); n != 1 {
				t.Errorf("the start pass read the Mate's state %d times, want 1", n)
			}
		})
	}
}
