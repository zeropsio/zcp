package hq

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// staleGit is a git on PATH whose transfer stalled: it says so in curl's
// words through git, exits 128 and leaves the bound it was given in env.
func staleGit(t *testing.T) (bin, seen string) {
	t.Helper()
	bin = t.TempDir()
	seen = filepath.Join(bin, "seen")
	script := "#!/bin/sh\n" +
		"printf '%s %s\\n' \"$GIT_HTTP_LOW_SPEED_LIMIT\" \"$GIT_HTTP_LOW_SPEED_TIME\" > '" + seen + "'\n" +
		"echo 'error: RPC failed; curl 28 Operation too slow. Less than 1 bytes/sec transferred the last 30 seconds' >&2\n" +
		"echo 'fatal: expected flush after ref listing' >&2\n" +
		"exit 128\n"
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, seen
}

// witness: internal/hq/git_run.go | if stall.Stalled() { → if false {
func TestRunGit_GSIDLE_AStalledTransferEndsWithOneLineNamingTheStall(t *testing.T) {
	bin, seen := staleGit(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	id := Identity{Origin: "https://hq.example", ProjectID: "project-1", Key: "runner-test-key"}
	var stdout, stderr bytes.Buffer
	code := RunGit(t.Context(), id, []string{"fetch", "origin"}, nil, &stdout, &stderr)
	if code != 128 {
		t.Errorf("exit = %d, want git's 128", code)
	}
	if got := strings.Count(stderr.String(), "zcp hq git: git stalled: no data for 30 s"); got != 1 {
		t.Errorf("the stall is named %d times, want once:\n%s", got, stderr.String())
	}
	bound, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if string(bound) != "1 30\n" {
		t.Errorf("git ran with low-speed limit and time %q, want \"1 30\"", bound)
	}
}

// witness: internal/hq/git_stall.go | w.tail = bytes.Clone(seen[max(0, len(seen)-len(gitStallLine)+1):]) → w.tail = nil
func TestStallWatch_GSWords_SeesTheStallSplitAcrossWritesAndPassesEveryByte(t *testing.T) {
	t.Parallel()
	line := "error: RPC failed; curl 28 " + string(gitStallLine) + " the last 30 seconds\n"
	for cut := 1; cut < len(line); cut += 7 {
		var out bytes.Buffer
		w := NewStallWatch(&out)
		_, _ = w.Write([]byte(line[:cut]))
		_, _ = w.Write([]byte(line[cut:]))
		if !w.Stalled() || out.String() != line {
			t.Fatalf("cut at %d: stalled = %v, passed %q", cut, w.Stalled(), out.String())
		}
	}
	var out bytes.Buffer
	w := NewStallWatch(&out)
	_, _ = w.Write([]byte("fatal: unable to access: Operation too slow\n"))
	if w.Stalled() {
		t.Error("a line without curl's whole words read as a stall")
	}
}
