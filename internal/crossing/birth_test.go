package crossing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// witness: internal/crossing/crossing.go | 	if !Unborn(h.Store, today...) { → 	if false {
func TestBirth_BirthEmpty_InstallOnly(t *testing.T) {
	w := newWorld(t)
	today := filepath.Join(t.TempDir(), "last-good")
	if err := Birth(context.Background(), w.host, carriedAssets(t), today); err != nil {
		t.Fatal(err)
	}
	want := []string{"mate-boot install --from " + w.host.StageDir}
	if !slices.Equal(w.cmds, want) {
		t.Fatalf("commands %v, want %v", w.cmds, want)
	}
	if _, err := os.Stat(w.host.Store.ImportPath()); err == nil {
		t.Error("a birth wrote import.json")
	}
	// The next container start: the loader's first run wrote state.json, so init installs nothing.
	w.cmds = nil
	if err := Birth(context.Background(), w.host, carriedAssets(t), today); !errors.Is(err, ErrNotUnborn) || len(w.cmds) != 0 {
		t.Fatalf("born container: err %v cmds %v, want ErrNotUnborn and no command", err, w.cmds)
	}
}

// witness: internal/crossing/crossing.go | 		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) { → 		if _, err := os.Lstat(p); false && err != nil {
func TestBirth_BirthToday_RefusesExistingMate(t *testing.T) {
	w := newWorld(t)
	dir := t.TempDir()
	today := filepath.Join(dir, "last-good")
	if err := os.Symlink(filepath.Join(dir, "v9.441.0"), today); err != nil { // dangling: today's link still counts
		t.Fatal(err)
	}
	if err := Birth(context.Background(), w.host, carriedAssets(t), filepath.Join(dir, "absent"), today); !errors.Is(err, ErrNotUnborn) || len(w.cmds) != 0 {
		t.Fatalf("today's Mate: err %v cmds %v, want ErrNotUnborn and no command", err, w.cmds)
	}
	if _, err := os.Stat(w.host.StageDir); err == nil {
		t.Error("a refused birth staged the carried files")
	}
}

// witness: internal/crossing/crossing.go | 	if verr := a.Verify(); verr != nil { → 	if verr := a.Verify(); false && verr != nil {
func TestBirth_BirthVerify_RefusesBeforeAnyEffect(t *testing.T) {
	w := newWorld(t)
	a := carriedAssets(t)
	a.Loader = []byte("tampered")
	if err := Birth(context.Background(), w.host, a); err == nil || len(w.cmds) != 0 {
		t.Fatalf("tampered loader: err %v cmds %v, want a refusal and no command", err, w.cmds)
	}
}
