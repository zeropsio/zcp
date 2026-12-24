package adapters

import (
	"os"
	"path/filepath"
	"testing"
)

// witness: internal/init/adapters/merge.go | return content.ReplaceManagedFile(path, data, old) → if err := content.ReplaceManagedFile(path+".new", data, nil); err != nil { return err }; return os.Rename(path+".new", path)
func TestSaveJSONFile_OFSETTINGS_ModeAndLinkStay(t *testing.T) {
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
		if err := SaveJSONFile(path, map[string]any{"a": 1}); err != nil {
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
		if data, err := LoadJSONFile(path); err != nil || data["a"] != 1.0 {
			t.Errorf("%s: %v, %v", tt.name, data, err)
		}
	}
}
