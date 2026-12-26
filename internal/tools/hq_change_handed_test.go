// Tests for: a change a person hands this Mate from a Mate that is gone
// (tools/hq_change.go hqTakeHanded, hq_change_open.go, hq_recipe.go), run
// against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/workflow"
)

// status is zerops_workflow action="status" in the lab.
func (l *hqLab) status() string {
	l.t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, l.mock, l.hq.client(), labMate, nil,
		workflow.NewEngine(l.stateDir, workflow.EnvContainer, nil), nil, l.stateDir, "", nil, l.ssh, l.rt, "")
	return getTextContent(l.t, callTool(l.t, srv, "zerops_workflow", map[string]any{"action": "status"}))
}

// TestGroupRecipe_AHandedProposalMovesOnItsOwnBranch: a recipe proposal a
// person hands this Mate from a Mate that is gone is its proposal now, and
// zcp moves it on the branch HQ keeps it on — never one of this Mate's own,
// which HQ binds to no change.
func TestGroupRecipe_AHandedProposalMovesOnItsOwnBranch(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	number := lab.hq.handOver(hq.RecipeRepo, hq.RecipeProposalTitle, "", map[string]string{recipeStageTier: bundle.StampTier("project:\n  name: shop\n", "p-gone")})
	handedHead := lab.hq.recipeHead("mate/p-gone/1")

	outcome := lab.proposeRecipe(lab.mock)

	if outcome.Created || !outcome.Committed || outcome.Change != number || outcome.Branch != "mate/p-gone/1" {
		t.Fatalf("outcome = %+v, want handed change #%d moved on mate/p-gone/1", outcome, number)
	}
	if !lab.hq.recipeHolds(handedHead, "mate/p-gone/1") {
		t.Error("the handed proposal's branch did not move forward from the gone Mate's push")
	}
	if got := lab.hq.recipeFiles("mate/p-gone/1"); got["README.md"] == "" {
		t.Errorf("the handed proposal's branch does not carry the recipe: %v", added(lab.hq.recipeFiles("main"), got))
	}
	if own := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "for-each-ref", "--format=%(refname)", "refs/heads/"+recipeBranch(number)); own != "" {
		t.Errorf("zcp pushed %s, a branch no change is bound to", own)
	}
}
