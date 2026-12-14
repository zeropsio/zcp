package init_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
)

// R-ID: review 12-14 (identity written atomically before birth)
// witness: internal/init/init_mate.go | 	if err := tmp.Chmod(0o600); err != nil { → 	if err := tmp.Chmod(0o644); err != nil {
func TestWriteMateEnv_InitEnvAtomic_PrivateNoTemp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := zcpinit.WriteMateEnv(runtime.Info{ProjectID: "nTV3oMB2SS634ImDJnQckg"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(mate.EnvFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	ents, err := os.ReadDir(filepath.Dir(mate.EnvFilePath()))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".mate-env-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
}
