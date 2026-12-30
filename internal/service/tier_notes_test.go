package service

import (
	"os"
	"path/filepath"
	"testing"
)

// witness: internal/service/service.go | "tier-services.json", "tier-utilities.json" → "tier-services.json"
func TestStart_MLNotes_OnlyTheTwoTierListsGo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "hq")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tier-services.json", "tier-utilities.json", "awaited-services.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := removeTierNotes(root); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "awaited-services.json" {
		t.Fatalf("left %v: %v", files, err)
	}
}
