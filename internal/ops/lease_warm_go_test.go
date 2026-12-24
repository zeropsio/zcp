//go:build unix

// Tests for: ops/lease_warm_go.go (docs/spec-workflows.md §8 DP-48), the
// container's states against the compile's, run by a local shell with a go of
// the test's own.
package ops

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// goStub writes each call with the toolchain asked for, and holds the first
// one while GO_READY names a pipe.
const goStub = `#!/bin/sh
echo "$GOTOOLCHAIN|$(pwd -P)|$*" >> "$HOME/go.calls"
if [ -n "$GO_READY" ]; then printf x > "$GO_READY"; read -r _ < "$GO_GATE"; fi
`

func goBox(t *testing.T, release string) *warmCloneBox {
	t.Helper()
	b := newWarmCloneBox(t, "sh")
	curl := "#!/bin/sh\nexit 7\n"
	if release != "" {
		curl = "#!/bin/sh\nprintf '" + release + "\\ntime 2026-12-02T00:00:00Z\\n'\n"
	}
	for name, body := range map[string]string{"go": goStub, "curl": curl} {
		if err := testexec.WriteFile(filepath.Join(b.stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// compile launches the compile; the returned wait ends once it has exited.
func (b *warmCloneBox) compile(t *testing.T, cloned bool, env ...string) (wait func()) {
	t.Helper()
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readEnd.Close() })
	path := append([]string{b.stubs}, filepath.SplitList(os.Getenv("PATH"))...)
	out, err := b.runPathWithFD(t, leaseWarmGoCommand(b.dir, cloned), path, writeEnd, env...)
	_ = writeEnd.Close()
	if err != nil || out != "" {
		t.Fatalf("the launch answered %q: %v", out, err)
	}
	return func() {
		t.Helper()
		if _, err := io.Copy(io.Discard, readEnd); err != nil {
			t.Fatal(err)
		}
	}
}

func (b *warmCloneBox) goCalls(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.home, "go.calls"))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func (b *warmCloneBox) stop(t *testing.T) {
	t.Helper()
	path := append([]string{b.stubs}, filepath.SplitList(os.Getenv("PATH"))...)
	if out, err := b.runPathWithFD(t, leaseWarmGoStop, path, nil); err != nil || out != "" {
		t.Fatalf("the stop answered %q: %v", out, err)
	}
}

// A free container with Go compiles what its next lease builds.
// witness: internal/ops/lease_warm_go.go | export GOTOOLCHAIN="$r" → :
// witness: internal/ops/lease_warm_go.go | -o /dev/null ./... && → -o /dev/null . &&
func TestLeaseWarmGo_CompilesWhatTheNextLeaseBuilds(t *testing.T) {
	t.Parallel()
	std := []string{"build " + warmGoCommon, "vet " + warmGoCommon, "build std"}
	for name, tc := range map[string]struct {
		release, toolchain string
		goMod              bool
		want               []string
	}{
		"a new app":                       {release: "go1.27.5", toolchain: "go1.27.5", want: std},
		"a new app, the release not read": {want: std},
		"a release that is no version":    {release: "<html>", want: std},
		"a repository with a go.mod":      {release: "go1.27.5", goMod: true, want: []string{"build -buildvcs=false -o /dev/null ./...", "vet ./..."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := goBox(t, tc.release)
			dir := filepath.Join(b.home, ".zcp", "warm")
			if tc.goMod {
				dir = b.dir
				b.git(t, "init", "-q")
				if err := os.WriteFile(filepath.Join(b.dir, ".git", leaseWarmStateFile), []byte("repo app\ndone\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(b.dir, "go.mod"), []byte("module app\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			b.compile(t, tc.goMod)()
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := make([]string, 0, len(tc.want))
			for _, args := range tc.want {
				want = append(want, tc.toolchain+"|"+resolved+"|"+args)
			}
			if got := b.goCalls(t); !slices.Equal(got, want) {
				t.Errorf("go ran %q, want %q", got, want)
			}
		})
	}
}

// The checkout of a lease ends a compile that runs, and one that
// has not begun never does.
// witness: internal/ops/lease_warm_go.go | kill -s TERM -- "-$p" → :
// witness: internal/ops/lease_warm_go.go | "[ -e taken ] && exit 0", → ":",
func TestLeaseWarmGo_IsGoneWhenTheContainerIsTaken(t *testing.T) {
	t.Parallel()
	b := goBox(t, "")
	pipes := t.TempDir()
	ready, gate := warmFIFO(t, pipes, "ready"), warmFIFO(t, pipes, "gate")
	wait := b.compile(t, false, "GO_READY="+ready, "GO_GATE="+gate)
	warmReceive(t, ready)

	b.compile(t, false)() // a second launch leaves the first one alone
	if got := b.goCalls(t); len(got) != 1 {
		t.Fatalf("go ran %q, want the first launch's one call", got)
	}

	b.stop(t)
	// A compile the stop left alive reads its way on and is counted below.
	for path, held := range map[string]string{ready: "", gate: strings.Repeat("\n", 8)} {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(held); err != nil {
			t.Fatal(err)
		}
	}
	wait()
	b.compile(t, false)()
	if got := b.goCalls(t); len(got) != 1 {
		t.Errorf("go ran %q after the container was taken, want nothing more", got)
	}
	b.stop(t)
}

// A container without Go gets nothing.
// witness: internal/ops/lease_warm_go.go | "for c in go flock setsid nice; do → "for c in; do
func TestLeaseWarmGo_LeavesAContainerWithoutGoAlone(t *testing.T) {
	t.Parallel()
	b := newWarmCloneBox(t, "/bin/sh")
	bin := t.TempDir()
	if out, err := b.runPathWithFD(t, leaseWarmGoCommand(b.dir, true), []string{bin}, nil); err != nil || out != "" {
		t.Fatalf("the launch answered %q: %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(b.home, ".zcp")); err == nil {
		t.Error("a container without Go got the compile's directory")
	}
}
