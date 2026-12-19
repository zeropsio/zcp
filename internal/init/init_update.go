package init

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zeropsio/zcp/internal/update"
)

// The units the in-place updater's crossing wrote (design mate-dev notes/designs/2026-12-10-zcp-inplace-update.md
// §2.1): one oneshot run of the store's last-good, and its timer. Mate-off removes what a container still holds.
const (
	unitDir         = "/etc/systemd/system"
	updateTimerName = "zcp-update.timer"
	// oldKeepName is the keep job the crossing replaced (Part 5).
	oldKeepName = "zcp-mate-fuse"
)

// removeOldKeep deletes the keep job's units: its timer, its template and the plain service an older
// keep job wrote (zcp-mate-fuse.service, left on 51 of 116 Mates by R1's first crossing). A run of it
// that is in flight ends by itself. A failure is named, never a stop.
func removeOldKeep() {
	timer := filepath.Join(unitDir, oldKeepName+".timer")
	var present []string
	for _, unit := range []string{timer, filepath.Join(unitDir, oldKeepName+"@.service"), filepath.Join(unitDir, oldKeepName+".service")} {
		if _, err := os.Stat(unit); !errors.Is(err, os.ErrNotExist) {
			present = append(present, unit)
		}
	}
	if len(present) == 0 {
		return
	}
	if present[0] == timer {
		if err := commandRunner("sudo", "systemctl", "disable", "--now", oldKeepName+".timer"); err != nil {
			fmt.Fprintf(os.Stderr, "    ! systemctl disable %s.timer failed (continuing): %v\n", oldKeepName, err)
		}
	}
	if err := commandRunner("sudo", append([]string{"rm", "-f"}, present...)...); err != nil {
		fmt.Fprintf(os.Stderr, "    ! remove %s units: %v\n", oldKeepName, err)
		return
	}
	if err := commandRunner("sudo", "systemctl", "daemon-reload"); err != nil {
		fmt.Fprintf(os.Stderr, "    ! systemctl daemon-reload: %v\n", err)
	}
}

// removeUpdater undoes the crossing when Mate is turned off (design §2.1): the units and the zcp store go,
// so a re-enable is a birth. The Mate's own store stays (spec §2.6).
func removeUpdater() error {
	// A run in flight would drive the Mate this step turns off: it stops first.
	_ = commandRunner("sudo", "systemctl", "disable", "--now", updateTimerName)
	_ = commandRunner("sudo", "systemctl", "stop", "zcp-update.service")
	removeOldKeep()
	if err := commandRunner("sudo", "rm", "-f", filepath.Join(unitDir, updateTimerName), filepath.Join(unitDir, "zcp-update.service")); err != nil {
		return fmt.Errorf("remove the updater's units: %w", err)
	}
	if err := commandRunner("sudo", "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if err := os.RemoveAll(update.MateStore().Dir); err != nil {
		return fmt.Errorf("remove the zcp store: %w", err)
	}
	return nil
}

// updaterInstalled says the crossing left something Mate-off must remove.
func updaterInstalled() bool {
	_, err := os.Stat(filepath.Join(unitDir, updateTimerName))
	return err == nil
}
