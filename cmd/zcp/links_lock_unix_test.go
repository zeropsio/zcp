//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/zeropsio/zcp/internal/links"
)

// witness: cmd/zcp/links.go | 			return func() { unlockLinksDir(f); f.Close() }, nil → 			return func() { f.Close() }, nil
func TestLockLinks_LCUnlock_ReleasedWhileACopyOfItsDescriptorLives(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, filepath.Dir(links.Path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := holdLinksDir(f, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A process forked while the lock is held keeps a copy of the folder's descriptor until its
	// exec closes it; the duplicate is that copy.
	copied, err := unix.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(copied)
	unlock()
	again, err := lockLinks(root, 0)
	if err != nil {
		t.Fatalf("the next write while a copy of the ended one's descriptor lives: %v", err)
	}
	again()
}
