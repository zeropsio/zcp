package workflow

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// META-ONDISK: a pair record is on disk before it takes its name, and its name
// is on disk before the old key's record goes. /dev/null takes the bytes and
// refuses the sync, a folder nobody may read takes the names and refuses it.
// witness: internal/workflow/service_meta.go | errors.Join(writeErr, f.Sync(), f.Close()) → errors.Join(writeErr, f.Close())
// witness: internal/workflow/service_meta.go | if err := syncServiceMetaNames(dir); err != nil { → if err := error(nil); err != nil {
func TestServiceMeta_METAOnDisk_AnUnsyncedRecordIsNoRecord(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has neither /dev/null nor a folder sync")
	}
	t.Run("its bytes", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		services := filepath.Join(stateDir, "services")
		if err := os.MkdirAll(services, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(os.DevNull, filepath.Join(services, "apppool.json.tmp")); err != nil {
			t.Fatal(err)
		}
		if err := WriteServiceMeta(stateDir, NewServiceMeta("apppool", topology.PlanModeStandard)); err == nil {
			t.Error("a record the disk refused to sync was taken as written")
		}
	})
	moved := NewServiceMeta("apppool", topology.PlanModeStandard)
	moves := map[string]func(stateDir string) error{
		"one part": func(stateDir string) error {
			_, err := rekeyServiceMeta(stateDir, "appdev", "apppool", func(_, _ *ServiceMeta) (*ServiceMeta, error) {
				return moved, nil
			})
			return err
		},
		"several parts": func(stateDir string) error {
			_, err := rekeyServiceMetas(stateDir, []string{"appdev", "apppool"}, func(map[string]*ServiceMeta) ([]*ServiceMeta, error) {
				return []*ServiceMeta{moved}, nil
			})
			return err
		},
	}
	for name, move := range moves {
		t.Run("its name, "+name, func(t *testing.T) {
			t.Parallel()
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			stateDir := t.TempDir()
			if err := WriteServiceMeta(stateDir, devKeyedPair()); err != nil {
				t.Fatal(err)
			}
			services := filepath.Join(stateDir, "services")
			if err := os.Chmod(services, 0o300); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(services, 0o700) })
			if err := move(stateDir); err == nil {
				t.Error("a move whose new name the disk refused to sync was taken as done")
			}
			if _, err := os.Stat(filepath.Join(services, "appdev.json")); err != nil {
				t.Errorf("the dev's record is gone before the pool's is on disk: %v", err)
			}
		})
	}
}
