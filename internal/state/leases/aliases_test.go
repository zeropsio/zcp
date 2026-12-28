// Tests for: internal/state/leases (aliases_SENTENCES.md).
package leases

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/aliases.go | For: disk.Always → For: 0
func TestHoldAliases_AXWait_TheNextInstallerWaitsForRelease(t *testing.T) {
	t.Parallel()
	if !KeysSupported {
		t.Skip("no SSH alias lock on Windows")
	}
	dir := state.At(t.TempDir())
	first, err := HoldAliases(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	waits := 0
	second, err := HoldAliases(dir, func() {
		waits++
		first.Release()
	})
	if waits == 0 {
		first.Release()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if waits != 1 {
		t.Errorf("the second installer reported contention %d times, want once", waits)
	}
	if release, err := disk.TakeWithin(dir, "leases/.aliases.lock", disk.Lock{File: 0o600, Shared: true}); err == nil {
		release()
		t.Error("a reader took the lock during installation")
	} else if !errors.Is(err, disk.ErrHeld) {
		t.Fatal(err)
	}
}

// witness: internal/state/leases/aliases.go | folder+"/.aliases.lock" → folder+"/aliases.lock"
func TestHoldAliases_AXLock_TheLockFileSurvivesEveryInstall(t *testing.T) {
	t.Parallel()
	if !KeysSupported {
		t.Skip("no SSH alias lock on Windows")
	}
	const lock = "leases/.aliases.lock"
	for _, content := range []string{"", "{", "unrelated bytes"} {
		dir := state.At(t.TempDir())
		if err := disk.Create(dir, lock, []byte(content), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
			t.Fatal(err)
		}
		held, err := HoldAliases(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		held.Release()
		if got, err := disk.Read(dir, lock); err != nil || string(got) != content {
			t.Errorf("lock holds %q (%v), want %q", got, err, content)
		}
	}
	dir := state.At(t.TempDir())
	if err := disk.Folder(dir, lock, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := HoldAliases(dir, nil)
	if err == nil {
		held.Release()
		t.Fatal("an installer bypassed a directory at the lock path")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != disk.Path(dir, lock) {
		t.Errorf("lock error = %v, want the failed open", err)
	}
}

// witness: internal/state/leases/aliases.go | + ".conf" → + ".json"
func TestHeldAliases_AXStage_OnlyTheInstallerReadsThePrivateCopy(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	held, err := HoldAliases(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	const content = "# Managed by zcp: dev-pool lease aliases, rewritten from .zcp/state/leases. Do not edit.\n"
	path, remove, err := held.Stage(content)
	if err != nil {
		t.Fatal(err)
	}
	if records, err := All(dir); err != nil || len(records) != 0 {
		t.Errorf("the lease listing sees the private copy or lock: %+v, %v", records, err)
	}
	if ok, err := filepath.Match(".aliases-*.conf", filepath.Base(path)); err != nil || !ok || filepath.Dir(path) != disk.Path(dir, "leases") {
		t.Fatalf("private copy at %q (%v), want a temporary file beside the leases", path, err)
	}
	name := "leases/" + filepath.Base(path)
	if got, err := disk.Read(dir, name); err != nil || string(got) != content {
		t.Errorf("private copy = %q (%v), want %q", got, err, content)
	}
	if KeysSupported {
		for file, mode := range map[string]fs.FileMode{"leases": 0o700, "leases/.aliases.lock": 0o600, name: 0o600} {
			info, err := disk.Info(dir, file)
			if err != nil || info.Mode().Perm() != mode {
				t.Errorf("%s = %v (%v), want mode %o", file, info, err, mode)
			}
		}
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Info(dir, name); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after cleanup the private copy returned %v, want no file", err)
	}
}
