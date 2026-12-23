package ops

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// TestPublicAddressesInCode_HCCodeRead_TheCommittedCodeIsRead: the project's
// own public addresses in the code of a real checkout, by file.
//
// witness: internal/ops/dev_server_migrate.go | -- . ':(exclude)*.md' ':(exclude,glob) → -- . ':(exclude,glob)
// witness: internal/ops/dev_server_migrate.go | ':(exclude,glob)**/.zcp/**' → ':(exclude,glob)**/.zcpx/**'
// witness: internal/ops/dev_server_migrate.go | !slices.Contains(found[file], address) → (!slices.Contains(found[file], address) || found != nil)
func TestPublicAddressesInCode_HCCodeRead_TheCommittedCodeIsRead(t *testing.T) {
	t.Parallel()
	const own, port = "https://apistage-3ca5.prg1.zerops.app", "https://apistage-3ca5-3000.prg1.zerops.app"
	dir := filepath.Join(t.TempDir(), "www")
	setup := "git init -q \"$0\"; cd \"$0\"; mkdir -p 'web page' .zcp; " +
		"echo \"a='" + own + "'; b='" + own + "/api'; c='" + port + "'; d='https://apistage-77.prg1.zerops.app'\" > 'web page/config.js'; " +
		"for f in README.md .zcp/dev-servers.json zerops.yaml; do cp 'web page/config.js' $f; done; " +
		"git add .; git -c user.name=t -c user.email=t@example.com commit -qm c; echo '" + own + "' > draft.js"
	if out, err := exec.CommandContext(t.Context(), "sh", "-ec", setup, dir).CombinedOutput(); err != nil {
		t.Fatalf("setup: %v: %s", err, out)
	}
	deps := LeaseDeps{SSH: localShell{root: dir}}
	got, err := PublicAddressesInCode(context.Background(), deps, "webpool-1", "/var/www", "3ca5")
	if want := map[string][]string{"web page/config.js": {own, port}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	for word, want := range map[string]bool{"config": false, "apistage": true, "prg": false} {
		if named, err := CodeNames(context.Background(), deps, "webpool-1", "/var/www", word); err != nil || named != want {
			t.Errorf("the code names %s: got %v, %v; want %v", word, named, err, want)
		}
	}
	if got, err := PublicAddressesInCode(context.Background(), deps, "webpool-1", "/var/www", "8a"); err != nil || len(got) != 0 {
		t.Fatalf("another project's label: got %v, %v; want none", got, err)
	}
}
