package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// PR-ONDISK: a retire record the disk does not confirm is not saved. A folder
// nobody may read takes the record and refuses the sync.
// witness: internal/tools/workflow_pool_migrate_retire.go | if err := ops.SyncPath(filepath.Dir(path)); err != nil { → if err := ops.SyncPath(filepath.Dir(path)); false {
func TestPoolRetireRecord_PROnDisk_ARefusedSyncIsAFailedSave(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	stateDir := t.TempDir()
	dir := filepath.Dir(poolRetireBundlePath(stateDir, "appdev"))
	if err := os.MkdirAll(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := savePoolRetireRecord(stateDir, &poolRetireRecord{Dev: "appdev", DevServiceID: "svc-dev", Phase: poolRetireDeleting}); err == nil {
		t.Error("a record the disk refused to sync was taken as saved")
	}
}
