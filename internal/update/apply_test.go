// Tests for: internal/update/apply.go — CanWrite.

package update

import (
	"os"
	"runtime"
	"testing"
)

func TestCanWrite_WritableDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if !CanWrite(dir) {
		t.Error("CanWrite should return true for writable temp dir")
	}
}

func TestCanWrite_ReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod not effective on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("root can write to any directory")
	}
	t.Parallel()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if CanWrite(dir) {
		t.Error("CanWrite should return false for read-only dir")
	}
}

func TestCanWrite_NonexistentDir(t *testing.T) {
	t.Parallel()

	if CanWrite("/nonexistent-dir-that-does-not-exist") {
		t.Error("CanWrite should return false for nonexistent dir")
	}
}
