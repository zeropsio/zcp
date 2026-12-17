package content

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

// RA-ATOMIC: a rewrite of the managed block that fails part-way leaves
// AGENTS.md byte for byte as it was, the person's lines outside the markers
// included, and leaves no temporary file behind. Not parallel: it swaps
// writeManaged.
// witness: internal/content/refresh_agents.go | werr := writeManaged(tmp, text) → werr := os.WriteFile(target, text[:len(text)/2], 0o600); _ = writeManaged(tmp, text)
func TestRefreshAgentsMD_RaAtomic_FailedWriteKeepsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	before := "# Mine\n\n<!-- ZCP:BEGIN -->\nold text\n<!-- ZCP:END -->\n\nKept below.\n"
	if err := os.WriteFile(path, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	orig := writeManaged
	writeManaged = func(*os.File, []byte) error { return errors.New("no space left on device") }
	t.Cleanup(func() { writeManaged = orig })

	if _, err := RefreshAgentsMD(path, runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}, false); err == nil {
		t.Fatal("a failed write reported no error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != before {
		t.Errorf("AGENTS.md changed by a failed write:\n%s", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("the directory holds %d entries, want AGENTS.md alone", len(entries))
	}
}

// RA-MODE: a rewrite keeps the file's mode.
// witness: internal/content/refresh_agents.go | if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil { → if err := os.Chmod(tmp.Name(), 0o600); err != nil {
func TestRefreshAgentsMD_RaMode_KeepsMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(path, []byte("<!-- ZCP:BEGIN -->\nold text\n<!-- ZCP:END -->\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := RefreshAgentsMD(path, runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}, false)
	if err != nil || !changed {
		t.Fatalf("refresh = %v, %v; want a rewrite", changed, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
}
