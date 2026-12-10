package init

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// The in-place updater's units (design mate-dev notes/designs/2026-12-10-zcp-inplace-update.md §2.1):
// one oneshot run of the store's last-good, and its timer. The timer is no target's want, so it never
// holds up a boot; init starts it on every boot.
const (
	unitDir         = "/etc/systemd/system"
	updateTimerName = "zcp-update.timer"
	// oldKeepName is the keep job the crossing deletes (Part 5).
	oldKeepName = "zcp-mate-fuse"
)

// Cross moves this Mate container to the in-place updater (design Part 5): seed the store with self
// (the running zcp, version) as last-good, write the updater's units and start its timer, point
// zerops@mate's ExecStart at the store's last-good, and delete the keep job's units. Every part is
// idempotent, so `zcp init` runs it first on every boot and R1's `zcp mate fuse` (the old timer's
// ExecStart) runs it again until it is through. An active Mate unit is re-created only after its
// drain says yes, so no turn is cut. The timer starts last: until zerops@mate runs from the store
// and the keep job is gone, the updater is not the Mate's one driver.
func Cross(self, version string) error {
	store := update.MateStore()
	if err := store.Seed(self, version); err != nil {
		return fmt.Errorf("seed the zcp store: %w", err)
	}
	if err := installUpdateUnits(store); err != nil {
		return err
	}
	if err := pointMateUnit(version); err != nil {
		return err
	}
	removeOldKeep()
	_ = os.Remove(filepath.Join(mate.Prefix(), "fuse.json"))
	// Enabled, so a boot whose install.sh replaced /usr/local/bin/zcp runs the updater even when
	// init fails before Cross (MATE-ZCP-068).
	if err := commandRunner("sudo", "systemctl", "enable", "--now", updateTimerName); err != nil {
		return fmt.Errorf("enable %s: %w", updateTimerName, err)
	}
	return nil
}

func installUpdateUnits(store update.Store) error {
	me, err := user.Current()
	if err != nil {
		return fmt.Errorf("find user: %w", err)
	}
	units := map[string]string{
		"zcp-update.service": "[Unit]\nDescription=zcp: update zcp and the Mate in place\n\n" +
			"[Service]\nType=oneshot\nUser=" + me.Uid + "\nEnvironment=HOME=" + update.MateHome + "\n" +
			"WorkingDirectory=" + mate.WorkspaceDir + "\nExecStart=" + store.LastGoodBinary() + " update run\n" +
			"TimeoutStartSec=30min\n",
		updateTimerName: "[Unit]\nDescription=zcp: in-place updater\n\n" +
			"[Timer]\nOnBootSec=60s\nOnUnitInactiveSec=60s\nRandomizedDelaySec=30s\nAccuracySec=1s\n" +
			"Unit=zcp-update.service\n\n[Install]\nWantedBy=timers.target\n",
	}
	changed, err := installUnits(units)
	if err != nil {
		return err
	}
	if changed {
		if err := commandRunner("sudo", "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w", err)
		}
	}
	return nil
}

// installUnits writes each unit file whose content differs, through a temp file and sudo install.
func installUnits(units map[string]string) (bool, error) {
	changed := false
	for name, body := range units {
		path := filepath.Join(unitDir, name)
		if have, err := os.ReadFile(path); err == nil && string(have) == body {
			continue
		}
		tmp, err := os.CreateTemp("", name+"-*")
		if err != nil {
			return changed, fmt.Errorf("stage %s: %w", name, err)
		}
		_, werr := tmp.WriteString(body)
		cerr := tmp.Close()
		if err := errors.Join(werr, cerr); err != nil {
			_ = os.Remove(tmp.Name())
			return changed, fmt.Errorf("stage %s: %w", name, err)
		}
		err = commandRunner("sudo", "install", "-m", "0644", tmp.Name(), path)
		_ = os.Remove(tmp.Name())
		if err != nil {
			return changed, fmt.Errorf("install %s: %w", path, err)
		}
		changed = true
	}
	return changed, nil
}

// pointMateUnit re-creates zerops@mate when systemd's ExecStart is not the store's last-good; `zsc
// unit` has only create and remove. A unit not yet registered is the Mate step's to create.
func pointMateUnit(version string) error {
	if !mateUnitFileExists() {
		return nil
	}
	unit := "zerops@" + mate.UnitName + ".service"
	out, err := commandOutput("systemctl", "show", "--property=ExecStart", "--value", unit)
	if err != nil {
		return fmt.Errorf("read %s ExecStart: %w", unit, err)
	}
	if strings.Contains(string(out), "path="+update.MateStore().LastGoodBinary()+" ") {
		return nil
	}
	active, _ := commandOutput("systemctl", "is-active", unit)
	running := strings.TrimSpace(string(active)) == "active"
	if running {
		if _, err := mate.DrainUpdate(context.Background(), version, true, false); err != nil {
			return fmt.Errorf("the Mate is not idle yet (%w); the next run crosses", err)
		}
	}
	fmt.Fprintf(os.Stderr, "    → pointing %s at the zcp store\n", unit)
	if err := commandRunner("sudo", "-E", "zsc", "unit", "remove", mate.UnitName); err != nil {
		return fmt.Errorf("zsc unit remove %s: %w", mate.UnitName, err)
	}
	if err := commandRunner("sudo", "-E", "zsc", "unit", "create", "--enable=false", "--start=false", mate.UnitName, mate.UnitCommand); err != nil {
		return fmt.Errorf("zsc unit create %s: %w", mate.UnitName, err)
	}
	if running {
		if err := commandRunner("sudo", "systemctl", "start", "--no-block", unit); err != nil {
			return fmt.Errorf("start %s: %w", unit, err)
		}
	}
	return nil
}

// removeOldKeep deletes the keep job's units: its timer, its template and the plain service an older
// keep job wrote (zcp-mate-fuse.service, left on 51 of 116 Mates by R1's first crossing). A run of it
// that is in flight (the alias that called Cross) ends by itself. A failure is named, never a stop: an
// old timer left runs the alias, which crosses again.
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

// removeUpdater undoes Cross when Mate is turned off (design §2.1): the units and the zcp store go,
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

// updaterInstalled says Cross left something Mate-off must remove.
func updaterInstalled() bool {
	_, err := os.Stat(filepath.Join(unitDir, updateTimerName))
	return err == nil
}
