package ops

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestReadConfigFileBeforeBranch_HCBeforeBranch: the file as main held it where the branch
// left main, never as main holds it since, and a read that failed is no empty
// file.
//
// sentence: HC-BEFOREBRANCH
//
// witness: internal/ops/dev_server_migrate.go | merge-base HEAD refs/remotes/origin/main → rev-parse refs/remotes/origin/main
// witness: internal/ops/dev_server_migrate.go | *) exit 3;; esac → *) exit 0;; esac
func TestReadConfigFileBeforeBranch_HCBeforeBranch(t *testing.T) {
	t.Parallel()
	const commit = "git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m c; "
	const main = "git update-ref refs/remotes/origin/main HEAD; "
	for _, tt := range []struct {
		name, setup, want string
		wantErr           bool
	}{
		{name: "main moved since", setup: "echo old > zerops.yaml; git add .; " + commit + "git branch work; echo new > zerops.yaml; git add .; " + commit + main + "git checkout -q work", want: "old\n"},
		{name: "no file there", setup: commit + main + "echo mine > zerops.yaml; git add .; " + commit},
		{name: "no common history", setup: commit + main + "git checkout -q --orphan other; " + commit},
		{name: "main not fetched", setup: commit, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "www")
			if out, err := exec.CommandContext(t.Context(), "sh", "-ec", "git init -q \"$0\"; cd \"$0\"; "+tt.setup, dir).CombinedOutput(); err != nil { //nolint:gosec // G204: the table's own commands, in a temp checkout
				t.Fatalf("setup: %v: %s", err, out)
			}
			got, err := ReadConfigFileBeforeBranch(context.Background(), LeaseDeps{SSH: localShell{root: dir}}, "webpool-1", "/var/www", "zerops.yaml")
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
