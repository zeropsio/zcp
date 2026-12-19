package ops

import (
	"fmt"
	"os"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/origintest"
	"github.com/zeropsio/zcp/internal/testgit"
)

// opsTestDir is the package's own temporary directory, gone after its run.
var opsTestDir string

// TestMain trusts, once for the whole package and before any test, the
// certificate of the HTTPS origins the origin-scratch tests serve
// (origintest): zcp's origin scratch speaks https alone
// (docs/spec-workflows.md §10 P-LP-20). Never changed after, so it is no
// state the tests share. testgit.Run isolates Git's inherited repository and
// user configuration and guards the enclosing checkout's configuration.
// non-parallel: package Git environment and origin CA are set once before tests.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "zcp-ops-test-")
	opsTestDir = dir
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := origintest.TrustCA(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := testgit.Run(m)
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
