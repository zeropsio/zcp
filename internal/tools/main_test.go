package tools

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/testgit"
)

// TestMain sets, once for the whole package and before any test, what the
// lab's tests (hq_lab_test.go) would otherwise each set in the process and so
// could not run in parallel: never changed after, it is no global state they
// share. Each lab's identity toward its fake HQ rides on its runtime.Info
// (runtime.HQLink) instead of the environment.
//   - Git runs with isolated configuration, and a package guard verifies that
//     the enclosing checkout's configuration stays byte-identical.
//   - GIT_SSL_CAINFO: zcp's own git against a fake HQ trusts its
//     certificate, one fixed certificate for every httptest TLS server.
//   - ZCP_STATUS_FILE: no case writes the machine's own Mate status file.
//   - the step-4c session-auth loop tries twice without a pause.
//
// zcp runs its own binary for some work (`zcp git <alias>` as the git relay,
// `zcp lease warm-clone`); inside `go test` that binary is this one, which
// would run every test again in each child and spawn further children. A
// call with a command, never a test flag, is such a run: it fails at once.
//
// non-parallel: package Git environment, origin CA and retry controls are set once before tests.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		fmt.Fprintf(os.Stderr, "%s is a test binary, not zcp: refusing %q\n", filepath.Base(os.Args[0]), os.Args[1:])
		os.Exit(2)
	}
	code, err := runPackageTests(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

func runPackageTests(m *testing.M) (int, error) {
	dir, err := os.MkdirTemp("", "zcp-tools-test-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := srv.Certificate().Raw
	srv.Close()
	caFile := filepath.Join(dir, "hq.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600); err != nil {
		return 0, err
	}
	if err := os.Setenv("GIT_SSL_CAINFO", caFile); err != nil {
		return 0, err
	}
	if err := os.Setenv(mate.EnvStatusFile, filepath.Join(dir, "mate-status.json")); err != nil {
		return 0, err
	}
	gitPushSessionAuthAttempts, gitPushSessionAuthDelay = 2, 0
	return testgit.Run(m), nil
}
