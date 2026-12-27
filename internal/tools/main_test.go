package tools

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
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
//   - a public repository's zerops.yaml is read from publicRepositoryYAML.
//   - the step-4c session-auth loop tries twice without a pause.
//   - a deploy waits 100 ms for its version's port, not 5 s.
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

// publicRepositoryYAML is the zerops.yaml of a public repository the package's
// tests build from: one setup named like the repository without its `-app`
// and hyphens, or the `prod` and `dev` most of our recipes' applications declare.
func publicRepositoryYAML(_ context.Context, rawURL string) (string, error) {
	if _, err := url.Parse(rawURL); err != nil {
		return "", err
	}
	name := strings.ReplaceAll(strings.TrimSuffix(path.Base(strings.TrimSuffix(rawURL, "/HEAD/zerops.yaml")), "-app"), "-", "")
	if name == "statichelloworld" {
		return "zerops:\n  - setup: prod\n    run:\n      base: static\n  - setup: dev\n    run:\n      base: nodejs@24\n      os: ubuntu\n", nil
	}
	return "zerops:\n  - setup: " + name + "\n    run:\n      base: alpine@3.21\n", nil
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
	defer ops.OverridePublicBuildYamlForTest(publicRepositoryYAML)()
	defer ops.OverridePortsWaitForTest(100*time.Millisecond, 10*time.Millisecond)()
	return testgit.Run(m), nil
}
