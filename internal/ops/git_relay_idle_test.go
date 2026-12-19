package ops

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/testexec"
)

// A relayed fetch whose transfer stalls: the dev service's git (a stand-in
// on its PATH) was given the low-speed bound, said curl's stall words and
// exited 128; the call passes git's exit and says once that git stalled.
// witness: internal/ops/git_brokered_relay.go | if code != 0 && stall.Stalled() { → if false {
// witness: internal/ops/git_brokered_relay.go | "-c", "http.lowSpeedTime="+strconv.Itoa(hq.GitStallSeconds), → "-c", "http.lowSpeedTime=0",
func TestBrokeredGit_GRIDLE_AStalledTransferEndsWithOneLineNamingTheStall(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	seen := filepath.Join(bin, "argv")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\"; done > '" + seen + "'\n" +
		"echo 'error: RPC failed; curl 28 Operation too slow. Less than 1 bytes/sec transferred the last 30 seconds' >&2\n" +
		"exit 128\n"
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	args, err := ParseBrokeredGitArgs([]string{"fetch", "origin"})
	if err != nil {
		t.Fatal(err)
	}
	runner := &shellRunner{sh: []string{"/bin/sh"}, env: []string{"HOME=" + t.TempDir(), "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "LC_ALL=C"}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code, err := RunBrokeredGitRelayed(ctx, runner, "appdev", t.TempDir(), args, BrokeredGitRelay{Identity: hq.Identity{Origin: "https://hq.example"}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil || code != 128 {
		t.Fatalf("code = %d, err = %v, want git's 128; stderr:\n%s", code, err, stderr.String())
	}
	if got := strings.Count(stderr.String(), "zcp git: git stalled: no data for 30 s"); got != 1 {
		t.Errorf("the stall is named %d times, want once:\n%s", got, stderr.String())
	}
	argv, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"http.lowSpeedLimit=1", "http.lowSpeedTime=30"} {
		if !strings.Contains("\n"+string(argv), "\n"+want+"\n") {
			t.Errorf("the relayed git was not given %s; its argv:\n%s", want, argv)
		}
	}
}
