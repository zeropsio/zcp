package ops

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unreadStream is an ssh that streams a few bytes into the file at path and
// leaves it a file nobody may read.
type unreadStream struct{ path string }

func (s unreadStream) StreamSSH(_ context.Context, _, _ string, stdout io.Writer) error {
	if _, err := io.WriteString(stdout, "bundle"); err != nil {
		return err
	}
	return os.Chmod(s.path, 0o200)
}

// PM-ONDISK: a bundle whose bytes or name the disk does not confirm is an
// error, and a verified file stays where it replaced the bundle before it. A
// file and a folder nobody may read take the writes and refuse the sync.
// witness: internal/ops/pool_migrate_bundle.go | if err := SyncPath(dir); err != nil { → if err := SyncPath(dir); err != nil && os.Remove(in.Path) == nil {
// witness: internal/ops/pool_migrate_bundle.go | if err := SyncPath(path); err != nil { → if err := SyncPath(path); false {
// witness: internal/ops/pool_migrate_bundle.go | []string{filepath.Dir(in.Path), filepath.Dir(filepath.Dir(in.Path))} → []string{filepath.Dir(filepath.Dir(in.Path))}
// witness: internal/ops/pool_migrate_bundle.go | []string{filepath.Dir(in.Path), filepath.Dir(filepath.Dir(in.Path))} → []string{filepath.Dir(in.Path)}
func TestPoolMigrateBundle_PMOnDisk_AnUnsyncedBundleIsNone(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	t.Run("its bytes", func(t *testing.T) {
		t.Parallel()
		part := filepath.Join(t.TempDir(), "dev.bundle.part")
		if _, _, err := streamPoolMigrateBundle(t.Context(), unreadStream{part}, "appdev", "/tmp/x", part); err == nil || !strings.Contains(err.Error(), "sync "+part) {
			t.Errorf("streamPoolMigrateBundle = %v, want the refused sync of %s", err, part)
		}
	})
	for _, unread := range []string{"state/migrate", "state"} {
		t.Run("its name in "+unread, func(t *testing.T) {
			t.Parallel()
			_, root, _ := bundleFixture(t)
			top := t.TempDir()
			path := filepath.Join(top, "state", "migrate", "dev.bundle")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			locked := filepath.Join(top, unread)
			if err := os.Chmod(locked, 0o300); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
			if _, err := BuildPoolMigrateBundle(t.Context(), &bundleLocalSSH{}, PoolMigrateBundleInput{
				Dev: "appdev", Root: root, WorkDir: filepath.Join(t.TempDir(), "zcp-pool-migrate"), Path: path,
			}); err == nil || !strings.Contains(err.Error(), "sync "+locked) {
				t.Errorf("BuildPoolMigrateBundle = %v, want the refused sync of %s", err, locked)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("the verified bundle was removed: %v", err)
			}
		})
	}
}
