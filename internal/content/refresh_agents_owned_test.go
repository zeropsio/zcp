package content

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/content/refresh_agents.go | target, mode, err := writtenFile(path, created) → target, mode, err := path, created, error(nil)
func TestReplaceManagedFile_RALINK_WritesWhereTheLinkLeads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		link string
		// writes is the file that holds the new text; "" when nothing is written.
		writes string
		ok     bool
	}{
		{"a file", "../else/there.md", "else/there.md", true},
		{"no file yet", "../else/new.md", "else/new.md", true},
		{"a link to a file", "../else/again.md", "else/there.md", true},
		{"up from a linked folder", "deep/../there.md", "else/there.md", true},
		{"no folder", "../gone/new.md", "", false},
		{"a folder", "../else", "", false},
		{"a device", os.DevNull, "", true},
		{"itself", "AGENTS.md", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			at := func(rel string) string { return filepath.Join(root, rel) }
			for _, dir := range []string{"ws", "else/deep"} {
				if err := os.MkdirAll(at(dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(at("else/there.md"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, target := range map[string]string{"ws/AGENTS.md": tt.link, "ws/deep": "../else/deep", "else/again.md": "there.md"} {
				if err := os.Symlink(target, at(name)); err != nil {
					t.Fatal(err)
				}
			}
			var read []byte
			if tt.writes == "else/there.md" {
				read = []byte("old")
			}
			err := ReplaceManagedFile(at("ws/AGENTS.md"), []byte("new"), read)
			if (err == nil) != tt.ok {
				t.Errorf("error %v, want one: %v", err, !tt.ok)
			}
			if got, err := os.Readlink(at("ws/AGENTS.md")); err != nil || got != tt.link {
				t.Errorf("the link reads %q, %v; want %q", got, err, tt.link)
			}
			if tt.writes != "" {
				if got := readText(t, at(tt.writes)); got != "new" {
					t.Errorf("%s holds %q", tt.writes, got)
				}
			}
		})
	}
}

// Not parallel: it swaps writeManaged for one that a save crosses.
// witness: internal/content/refresh_agents.go | const rewriteTries = 3 → const rewriteTries = 1
func TestRewriteManagedFile_RARETRY_SaveAndChangeStay(t *testing.T) {
	orig := writeManaged
	t.Cleanup(func() { writeManaged = orig })
	for _, tt := range []struct {
		saves   int
		want    string
		wantErr bool
	}{
		{saves: 0, want: "first+zcp"},
		{saves: 2, want: "save 2+zcp"},
		{saves: 3, want: "save 3", wantErr: true},
	} {
		path := filepath.Join(t.TempDir(), "AGENTS.md")
		if err := os.WriteFile(path, []byte("first"), 0o644); err != nil {
			t.Fatal(err)
		}
		saved := 0
		writeManaged = func(f *os.File, b []byte) error {
			if saved < tt.saves {
				saved++
				if err := os.WriteFile(path, []byte("save "+strconv.Itoa(saved)), 0o644); err != nil {
					return err
				}
			}
			return orig(f, b)
		}
		err := RewriteManagedFile(path, func(old []byte) ([]byte, error) { return []byte(string(old) + "+zcp"), nil })
		if (err != nil) != tt.wantErr {
			t.Errorf("%d saves: error %v, want one: %v", tt.saves, err, tt.wantErr)
		}
		if got := readText(t, path); got != tt.want {
			t.Errorf("%d saves: the file holds %q, want %q", tt.saves, got, tt.want)
		}
	}
}

// witness: internal/content/mate_rules.go | !os.IsNotExist(err) && !OneFile(agentsPath, claudePath) → !os.IsNotExist(err)
func TestRefreshAgentContext_RAONEFILE_RulesStand(t *testing.T) {
	t.Parallel()
	rt := runtime.Info{}
	body, err := BuildAgentsMD(rt, false)
	if err != nil {
		t.Fatal(err)
	}
	for file, link := range map[string]string{"AGENTS.md": "CLAUDE.md", "CLAUDE.md": "AGENTS.md"} {
		dir := t.TempDir()
		agents, claude := filepath.Join(dir, "AGENTS.md"), filepath.Join(dir, "CLAUDE.md")
		old := "mine\n" + wrapManagedBlock("old rules") + "mine too\n"
		if err := os.WriteFile(filepath.Join(dir, file), []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(file, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := RefreshAgentContext(agents, claude, rt, false, RepoRead{}); err != nil {
			t.Fatal(err)
		}
		if got, want := readText(t, agents), "mine\n"+wrapManagedBlock(body)+"mine too\n"; got != want {
			t.Errorf("with %s a link to %s the file holds\n%s\nwant\n%s", link, file, got, want)
		}
	}
}

// witness: internal/content/markers.go | from = next → _ = next
func TestMarkerBlock_RABLOCK_NearestBeginAboveTheEnd(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, text string
		want       string
		ok         bool
	}{
		{"none", "mine\n", "", false},
		{"a whole block", "mine\nBEGIN\nold\nEND\nmine\n", "BEGIN\nold\nEND\n", true},
		{"no newline at the end", "BEGIN\nold\nEND", "BEGIN\nold\nEND", true},
		{"no end", "BEGIN\nold\n", "", false},
		{"no begin", "old\nEND\n", "", false},
		{"an end above the begin", "END\nBEGIN\n", "", false},
		{"a begin without an end above a whole block", "BEGIN\nmine\nBEGIN\nold\nEND\n", "BEGIN\nold\nEND\n", true},
		{"a whole block above a begin without an end", "BEGIN\nold\nEND\nBEGIN\nmine\n", "BEGIN\nold\nEND\n", true},
		{"two whole blocks", "BEGIN\n1\nEND\nBEGIN\n2\nEND\n", "BEGIN\n1\nEND\n", true},
	} {
		from, to, ok := MarkerBlock(tt.text, "BEGIN", "END")
		if ok != tt.ok || tt.text[from:to] != tt.want {
			t.Errorf("%s: %q, %v; want %q, %v", tt.name, tt.text[from:to], ok, tt.want, tt.ok)
		}
	}
}
