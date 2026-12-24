package adapters

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// witness: internal/init/adapters/merge.go | return content.RewriteManagedFile(path, → text, _ := os.ReadFile(path); _ = os.Remove(path); _ = os.WriteFile(path, text, 0o644); return content.RewriteManagedFile(path,
func TestEditJSONFile_OFSETTINGS_ModeAndLinkStay(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		link  bool
		there bool
		mode  os.FileMode
	}{
		{"a private file", false, true, 0o600},
		{"a link to a private file", true, true, 0o600},
		{"a link to nothing", true, false, 0o644},
		{"no file", false, false, 0o644},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "settings.json")
		written := path
		if tt.link {
			written = filepath.Join(dir, "shared.json")
			if err := os.Symlink("shared.json", path); err != nil {
				t.Fatal(err)
			}
		}
		if tt.there {
			if err := os.WriteFile(written, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := EditJSONFile(path, func(data map[string]any) error {
			data["a"] = "b"
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		info, err := os.Lstat(written)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if info.Mode() != tt.mode {
			t.Errorf("%s: mode %v, want %v", tt.name, info.Mode(), tt.mode)
		}
		if tt.link {
			if target, err := os.Readlink(path); err != nil || target != "shared.json" {
				t.Errorf("%s: the link reads %q, %v", tt.name, target, err)
			}
		}
		if data, err := LoadJSONFile(path); err != nil || data["a"] != "b" {
			t.Errorf("%s: %v, %v", tt.name, data, err)
		}
	}
}

// witness: internal/content/refresh_agents.go | const rewriteTries = 3 → const rewriteTries = 1
func TestEditJSONFile_OFMEANWHILE_ASaveMeanwhileStays(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		saves int
		want  string // zcp's entry in the file, "" when it gave up
	}{
		{"no save", 0, "zcp"},
		{"a save meanwhile", 1, "zcp"},
		{"a save at every try", 100, ""},
	} {
		path := filepath.Join(t.TempDir(), "claude.json")
		save := func(n int) {
			if err := os.WriteFile(path, fmt.Appendf(nil, `{"saved":"%d"}`, n), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		save(0)
		saved := 0
		err := EditJSONFile(path, func(data map[string]any) error {
			if saved < tt.saves {
				saved++
				save(saved)
			}
			data["own"] = "zcp"
			return nil
		})
		if gaveUp := err != nil; gaveUp != (tt.want == "") {
			t.Errorf("%s: %v", tt.name, err)
		}
		data, err := LoadJSONFile(path)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if own, _ := data["own"].(string); data["saved"] != fmt.Sprint(saved) || own != tt.want {
			t.Errorf("%s: the file holds %v after save %d", tt.name, data, saved)
		}
	}
}
