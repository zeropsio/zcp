package ops

import (
	"path/filepath"
	"strings"
	"testing"
)

// Every Node the command starts gets the service's heap, and the service's
// other NODE_OPTIONS stay; a heap size already there, or one the command sets
// itself, stands, and with the maximum unknown nothing is set.
// witness: internal/ops/node_heap.go | *max[-_]old[-_]space[-_]size*|*max[-_]heap[-_]size*) ;; → *max[-_]old[-_]space[-_]size*) ;;
func TestNodeHeap_NhFollows_TheServiceUnlessASizeIsSet(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	writeFakeSudo(t, bin, filepath.Join(t.TempDir(), "sudo-args"), 0)
	show := []string{"/bin/sh", "-c", `echo "$NODE_OPTIONS"`}
	two := NodeHeap{MaxRAMGB: 2, LimitMB: 1536}
	for _, tc := range []struct {
		name string
		heap NodeHeap
		argv []string
		env  string
		want string
	}{
		{"nothing set", two, show, "NODE_ENV=x", "--max-old-space-size=1536"},
		{"other options", two, show, "NODE_OPTIONS=--enable-source-maps", "--enable-source-maps --max-old-space-size=1536"},
		{"the service's own", two, show, "NODE_OPTIONS=--max-old-space-size=300", "--max-old-space-size=300"},
		{"its other spelling", two, show, "NODE_OPTIONS=--max_old_space_size=300", "--max_old_space_size=300"},
		{"its whole heap", two, show, "NODE_OPTIONS=--max-heap-size=384 --max-semi-space-size=8", "--max-heap-size=384 --max-semi-space-size=8"},
		{"the command's own", two, []string{"/bin/sh", "-c", `NODE_OPTIONS=--max-old-space-size=9; echo "$NODE_OPTIONS"`}, "NODE_ENV=x", "--max-old-space-size=9"},
		{"maximum unknown", NodeHeap{}, show, "NODE_ENV=x", ""},
	} {
		stdout, stderr, code := runScoped(t, BuildServiceRunCommand(t.TempDir(), tc.argv, tc.heap, ""), bin, "", tc.env)
		if got := strings.TrimSpace(stdout); code != 0 || got != tc.want {
			t.Errorf("%s: exit %d, NODE_OPTIONS %q, stderr %q; want %q", tc.name, code, got, stderr, tc.want)
		}
	}
}
