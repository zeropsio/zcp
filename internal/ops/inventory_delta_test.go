// Tests for: ops/inventory_content.go — the read of what main holds runs in a real repository.

package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// IN-PATHS — For a few unquoted paths, Git compares only those paths across landings. Every landing and the proof for quoted or large path sets survive.
// witness: internal/ops/inventory_content.go | set -- "$@" "$path" → set -- "$@"
func TestInventory_INPaths_KeepsEveryLanding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		count      int
		limited    bool
	}{
		{"literal", ":(glob)* file", 1, true},
		{"quoted", "a\tb\n", 1, false},
		{"large", strings.Repeat("x", 160), 140, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tree := filepath.Join(root, "tree")
			runGit(t, root, "init", "-q", "-b", "main", tree)
			runGit(t, tree, "config", "user.email", "test@example.invalid")
			runGit(t, tree, "config", "user.name", "test")
			hqSeed(t, tree)
			runGit(t, tree, "checkout", "-qb", "topic")
			for i := range tc.count {
				writeFile(t, filepath.Join(tree, fmt.Sprintf("%s%d", tc.path, i)), []byte("first"))
			}
			runGit(t, tree, "add", "-A")
			runGit(t, tree, "commit", "-qm", "topic")
			head := runGit(t, tree, "rev-parse", "HEAD")
			runGit(t, tree, "checkout", "-q", "main")
			writeFile(t, filepath.Join(tree, "unrelated file0"), []byte("other"))
			runGit(t, tree, "add", "-A")
			runGit(t, tree, "commit", "-qm", "unrelated")
			runGit(t, tree, "cherry-pick", head)
			writeFile(t, filepath.Join(tree, tc.path+"0"), []byte("later"))
			runGit(t, tree, "commit", "-qam", "edit again")
			runGit(t, tree, "update-ref", "refs/remotes/origin/main", "HEAD")

			log := filepath.Join(root, "raw")
			wrapper := `#!/bin/sh
PATH=${PATH#*:}
case " $* " in
	*' log '*) git "$@" | tee ` + shellQuote(log) + ` ;;
	*) exec git "$@" ;;
esac
`
			if err := testexec.WriteFile(filepath.Join(root, "git"), []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := "PATH=" + shellQuote(root) + ":$PATH " + inventoryContentCommand(tree, inventoryContentSources{}, []string{head}, "", "")
			out, err := localShell{}.ExecSSH(t.Context(), "", cmd)
			if err != nil {
				t.Fatalf("read content: %v\n%s", err, out)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if tc.limited && strings.Contains(string(raw), "unrelated file0") {
				t.Error("Git emitted an unrelated file in the landing log")
			}
			if strings.Count(string(out), "@@ landing ") != 3 || inventoryContentOnMain(string(out)).held[head] != inventoryTreeHeld {
				t.Errorf("missing landing or content proof for %s", head)
			}
		})
	}
}

// IN-DELTA — Proof that main holds a branch's work reads only what the branch changed: main's other files and the other files of its landings stay in the container.
// witness: internal/ops/inventory_content.go | $0 in wanted' || exit 1 → 1' || exit 1
// witness: internal/ops/inventory_content.go | $2 in changed {differs = 1} → $2 in changed {differs = 0}
func TestInventory_INDelta_ReadsOnlyWhatTheBranchChanged(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin, tree := filepath.Join(root, "origin.git"), filepath.Join(root, "tree")
	runGit(t, root, "init", "-q", "--bare", origin)
	runGit(t, root, "clone", "-q", origin, tree)
	runGit(t, tree, "config", "user.email", "mate@example.invalid")
	runGit(t, tree, "config", "user.name", "mate")
	put := func(name, body string, mode os.FileMode) {
		t.Helper()
		at := filepath.Join(tree, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(at, mode); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(tree, name)); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(words string) {
		t.Helper()
		runGit(t, tree, "add", "-A")
		runGit(t, tree, "commit", "-q", "-m", words)
	}
	runGit(t, tree, "checkout", "-q", "-B", "main")
	for _, name := range []string{"a file.txt", "mode.sh", "gone.txt", "again.txt", "apart.txt", "unrelated/one.txt", "unrelated/two.txt"} {
		put(name, "base\n", 0o644)
	}
	commit("base")
	branches := []struct {
		name   string
		change func()
		want   inventoryContentProof
	}{
		{"landed", func() { put("a file.txt", "landed\n", 0o644) }, inventoryTreeHeld},
		{"removed", func() { remove("gone.txt") }, inventoryTreeHeld},
		{"edited-again-on-main", func() { put("again.txt", "first\n", 0o644) }, inventoryTreeHeld},
		{"other-mode", func() { put("mode.sh", "run\n", 0o644) }, 0},
		{"other-edit", func() { put("apart.txt", "branch\n", 0o644) }, 0},
		{"part-landed", func() { put("a file.txt", "landed\n", 0o644); put("new.txt", "new\n", 0o644) }, 0},
		{"folder-on-main", func() { put("place", "file\n", 0o644) }, 0},
	}
	heads := make([]string, 0, len(branches))
	for _, branch := range branches {
		runGit(t, tree, "checkout", "-q", "-b", branch.name, "main")
		branch.change()
		commit(branch.name)
		heads = append(heads, strings.TrimSpace(runGit(t, tree, "rev-parse", "HEAD")))
	}
	runGit(t, tree, "checkout", "-q", "main")
	put("again.txt", "first\n", 0o644)
	put("unrelated/one.txt", "landed beside\n", 0o644)
	commit("first landing")
	put("again.txt", "second\n", 0o644)
	put("a file.txt", "landed\n", 0o644)
	put("mode.sh", "run\n", 0o755)
	put("apart.txt", "main\n", 0o644)
	put("place/inside.txt", "main\n", 0o644)
	remove("gone.txt")
	commit("second landing")
	runGit(t, tree, "push", "-q", "origin", "main")

	output, err := localShell{}.ExecSSH(t.Context(), "pool-1", inventoryContentCommand(tree, inventoryContentSources{}, heads, "", ""))
	if err != nil {
		t.Fatalf("read content: %v\n%s", err, output)
	}
	if strings.Contains(string(output), "unrelated/") {
		t.Errorf("the read carries files no branch changed:\n%s", output)
	}
	held := inventoryContentOnMain(string(output)).held
	for i, branch := range branches {
		if got := held[heads[i]]; got != branch.want {
			t.Errorf("%s: content proof = %v, want %v", branch.name, got, branch.want)
		}
	}
}
