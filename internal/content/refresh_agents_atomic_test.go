package content

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

	if _, _, err := RefreshAgentContext(path, filepath.Join(dir, "CLAUDE.md"), runtime.Info{InContainer: true, ServiceName: "zcp"}, false, RepoRead{}); err == nil {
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
// witness: internal/content/refresh_agents.go | return path, info.Mode().Perm(), nil → return path, info.Mode().Perm() & 0o600, nil
func TestRefreshAgentsMD_RaMode_KeepsMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(path, []byte("<!-- ZCP:BEGIN -->\nold text\n<!-- ZCP:END -->\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, _, err := RefreshAgentContext(path, filepath.Join(filepath.Dir(path), "CLAUDE.md"), runtime.Info{InContainer: true, ServiceName: "zcp"}, false, RepoRead{})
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

// witness: internal/content/refresh_agents.go | if target, _, err := writtenFile(path, created); err == nil { → if target, _, err := writtenFile(path, created); err != nil {
// witness: internal/content/refresh_agents.go | time.Since(info.ModTime()) > crashedWriteAge → true
// witness: internal/content/refresh_agents.go | strings.Trim(number, "0123456789") != "" → false
func TestRewriteSecretFile_RALEFTOVER_CrashedWritesGo(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{"changes nothing": "old", "a new text": "new"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, ".mcp.json")
			hourAgo := time.Now().Add(-time.Hour)
			for file, old := range map[string]bool{
				".mcp.json": true, ".mcp.json.tmp-123": true, ".mcp.json.tmp-456": false, ".mcp.json.tmp-mine": true, ".env.tmp-7": true,
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				if old {
					if err := os.Chtimes(filepath.Join(dir, file), hourAgo, hourAgo); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := RewriteSecretFile(path, func([]byte) ([]byte, error) { return []byte(text), nil }); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			left := make([]string, 0, len(entries))
			for _, entry := range entries {
				left = append(left, entry.Name())
			}
			if want := []string{".env.tmp-7", ".mcp.json", ".mcp.json.tmp-456", ".mcp.json.tmp-mine"}; !slices.Equal(left, want) {
				t.Errorf("left %q, want %q", left, want)
			}
		})
	}
}
