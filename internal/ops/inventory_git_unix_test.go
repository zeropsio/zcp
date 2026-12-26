//go:build unix

// Tests for: ops/inventory_git.go — the inventory's one read of Git runs in a real repository
// (docs/spec-mate.md §2.8, `unpushed`).

package ops

import (
	"context"
	"path/filepath"
	"testing"
)

// A branch cut from another one that is in Git holds only its own commits: the other's are never
// counted as work this copy alone holds, whatever its own branch is called.
// witness: internal/ops/inventory_git.go | rev-list --count "$1" --not ` + gitSavedRefs + ` → rev-list --count "$1" --not refs/remotes/origin/main
func TestReadInventoryGit_BranchNeverPushed_CountsOnlyWhatGitLacks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin, tree := filepath.Join(root, "origin.git"), filepath.Join(root, "tree")
	runGit(t, root, "init", "-q", "--bare", origin)
	runGit(t, root, "clone", "-q", origin, tree)
	commit := func(words string) { runGit(t, tree, "commit", "-q", "--allow-empty", "-m", words) }
	runGit(t, tree, "config", "user.email", "mate@example.invalid")
	runGit(t, tree, "config", "user.name", "mate")
	runGit(t, tree, "checkout", "-q", "-B", "main")
	commit("base")
	runGit(t, tree, "push", "-q", "origin", "main")
	runGit(t, tree, "checkout", "-q", "-b", "crew-run")
	commit("one")
	commit("two")
	runGit(t, tree, "push", "-q", "origin", "crew-run")
	runGit(t, tree, "checkout", "-q", "-b", "follow-up")
	commit("own")
	runGit(t, tree, "checkout", "-q", "-b", "review", "crew-run")

	read, err := readInventoryGit(context.Background(), localShell{}, "pool-1", tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.checkouts) != 1 || read.checkouts[0].branch != "review" || read.checkouts[0].unpushed != 0 {
		t.Errorf("checkout of pushed work under a new name: %+v, want review with 0 unpushed", read.checkouts)
	}
	got := map[string]int{}
	for _, branch := range read.branches {
		got[branch.name] = branch.unpushed
	}
	if got["follow-up"] != 1 || got["crew-run"] != 0 {
		t.Errorf("unpushed by branch: %v, want follow-up 1 and crew-run 0", got)
	}
}
