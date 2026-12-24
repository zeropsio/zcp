package ops

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// TestBranchFiles_HCBranchFiles: main moves on in left.txt after the branch
// left it, so only the branch's own files are its.
//
// sentence: HC-BRANCHFILES
//
// witness: internal/ops/dev_server_migrate.go | diff --name-only --no-renames \"$start\" → diff --name-only --no-renames refs/remotes/origin/main
// witness: internal/ops/dev_server_migrate.go | diff --name-only --no-renames → diff --name-only -M
func TestBranchFiles_HCBranchFiles(t *testing.T) {
	t.Parallel()
	const commit = "git add -A; git -c user.name=t -c user.email=t@example.com commit -qm c; "
	dir := filepath.Join(t.TempDir(), "www")
	setup := "git init -q -b main \"$0\"; cd \"$0\"; echo a line of text > old.txt; echo 1 > left.txt; " + commit +
		"git checkout -qb feature; mkdir 'a b'; echo x > 'a b/ž.txt'; git mv old.txt new.txt; " + commit +
		"git checkout -q main; echo 2 > left.txt; " + commit + "git update-ref refs/remotes/origin/main main; git checkout -q feature"
	if out, err := exec.CommandContext(t.Context(), "sh", "-ec", setup, dir).CombinedOutput(); err != nil {
		t.Fatalf("setup: %v: %s", err, out)
	}
	deps := LeaseDeps{SSH: localShell{root: dir}}
	got, err := BranchFiles(context.Background(), deps, "webpool-1", "/var/www", "feature")
	if want := []string{"a b/ž.txt", "new.txt", "old.txt"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	if got, err := BranchFiles(context.Background(), deps, "webpool-1", "/var/www", "nowhere"); err == nil {
		t.Fatalf("a branch not there answered %q, want an error", got)
	}
}
