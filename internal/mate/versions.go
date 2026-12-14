package mate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/update"
)

// The versions a container holds, and the one choice made from them
// (docs/spec-mate.md §2.1a). Every fact lives under Prefix(): `current` names
// the version the unit starts, `last-good` the newest version that came up
// under this zcp, `failed-version` the newest version that did not, versions/<v>
// the downloaded versions, manifest.json the release list as last read, and
// dev-pin.json the dev pin (devpin.go). The start job (Start) is the one writer
// of the two links and the failed version.

// LastGoodLink names the newest version that came up under this zcp.
func LastGoodLink() string { return filepath.Join(Prefix(), "last-good") }

// FailedVersionPath holds the newest version that did not come up, as text.
func FailedVersionPath() string { return filepath.Join(Prefix(), "failed-version") }

// Versions is what a container holds about which Mate runs. An empty field is
// a fact that is not there: nothing installed, nothing came up, nothing failed,
// no active dev pin.
type Versions struct {
	Current  string
	LastGood string
	Failed   string
	DevPin   *DevPin
}

// ReadVersions reads the versions the container holds and the dev pin active
// now. A link or record that cannot be read is one that is not there.
func ReadVersions() Versions {
	var v Versions
	v.Current, _ = RunningVersion()
	v.LastGood, _ = LastGoodVersion()
	if raw, err := os.ReadFile(FailedVersionPath()); err == nil {
		v.Failed = strings.TrimSpace(string(raw))
	}
	if pin, ok := ActiveDevPin(time.Now()); ok {
		v.DevPin = &pin
	}
	return v
}

// VersionToRun is the one answer to "which Mate runs", read by the start job
// that launches it and by the keep job that restarts for it: the release the
// release list names (latest, "" when the list was not read) when update.Due
// offers it over last-good, it is not the failed version and not older than current;
// otherwise current, or last-good when current is missing or older. It never
// moves current back: a release list that is missing or goes backwards
// changes nothing, and a current newer than last-good runs and is judged by
// its start, whose verdict alone returns it to last-good (Start.down). Whether
// latest is due is update.Due, the updater's own rule: a dev build at or above
// MinimumMateVersion in current is kept only under an active dev pin, and
// without one it is nothing to keep. "" when nothing is installed.
func VersionToRun(v Versions, latest string) string {
	if IsDevVersion(v.Current) {
		if v.DevPin != nil && !BelowFloor(v.Current) {
			return v.Current
		}
		v.Current = ""
	}
	if update.Due(latest, v.LastGood, v.Failed, false, v.DevPin != nil) && !VersionOlder(latest, v.Current) {
		return latest
	}
	if v.Current == "" || VersionOlder(v.Current, v.LastGood) {
		return v.LastGood
	}
	return v.Current
}

// LastGoodVersion is the version last-good names.
func LastGoodVersion() (string, error) {
	dir, err := linkedVersionDir(LastGoodLink())
	if err != nil {
		return "", err
	}
	return installedVersionIn(dir)
}

// canBeLastGood says whether version may become last-good: never a dev build,
// nor a release below MinimumMateVersion, a contract this zcp no longer drives.
func canBeLastGood(version string) bool {
	return !IsDevVersion(version) && !VersionOlder(version, MinimumMateVersion)
}

// PlaceDev installs the dev Mate build in tarball into its own version directory for a request to
// name, and answers its version: refused when the build names a release (a dev build never takes a
// release's name) or a version below MinimumMateVersion, or fails its smoke test. A version already
// held is kept only when it came from the same tarball: another build under its name is refused, as
// update.Store.PlaceDev refuses it for zcp.
func PlaceDev(ctx context.Context, tarball string) (string, error) {
	sum, err := fileSHA256(tarball)
	if err != nil {
		return "", err
	}
	staging := filepath.Join(VersionsDir(), fmt.Sprintf(".dev-%d", os.Getpid()))
	if err := os.RemoveAll(staging); err != nil {
		return "", fmt.Errorf("clear %s: %w", staging, err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	// A dev Mate declaring last-good's dependencies reuses last-good's (stageFromInstalled); npm otherwise.
	reused := false
	if base, err := linkedVersionDir(LastGoodLink()); err == nil {
		if reused, err = stageFromInstalled(ctx, base, staging, tarball); err != nil {
			return "", err
		}
	}
	if !reused {
		if err := npmInstallTarball(ctx, staging, tarball); err != nil {
			return "", err
		}
	}
	v, err := installedVersionIn(staging)
	switch {
	case err != nil:
		return "", err
	case !IsDevVersion(v):
		return "", fmt.Errorf("a dev Mate names a version no release names (<base>-dev.g<sha>.<build time>), not %q", v)
	case BelowFloor(v):
		return "", &BelowFloorError{Installed: v, Minimum: MinimumMateVersion}
	}
	if held, err := installedVersionIn(VersionDir(v)); err == nil && held == v {
		if b, err := os.ReadFile(filepath.Join(VersionDir(v), devTarballSum)); err != nil || strings.TrimSpace(string(b)) != sum {
			return "", fmt.Errorf("another build is held as %s: a dev Mate names its commit and build time, so build again", v)
		}
		return v, nil
	}
	if err := smokeTestInstall(ctx, staging); err != nil {
		return "", err
	}
	if err := os.RemoveAll(VersionDir(v)); err != nil {
		return "", fmt.Errorf("clear %s: %w", VersionDir(v), err)
	}
	if err := os.WriteFile(filepath.Join(staging, devTarballSum), []byte(sum+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("record dev Mate %s: %w", v, err)
	}
	if err := os.Rename(staging, VersionDir(v)); err != nil {
		return "", fmt.Errorf("place dev Mate %s: %w", v, err)
	}
	return v, nil
}

// devTarballSum names the file in a dev Mate's version directory holding its tarball's sha256.
const devTarballSum = ".dev-tarball-sha256"

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SetLastGood points the Mate's last-good at the installed version v: the updater's commit of a Mate
// candidate (design §2.2), the one writer of it after birth.
func SetLastGood(v string) error {
	if _, err := installedVersionIn(VersionDir(v)); err != nil {
		return fmt.Errorf("set Mate last-good to %s: %w", v, err)
	}
	if err := replaceLink(LastGoodLink(), VersionDir(v)); err != nil {
		return err
	}
	pruneOldVersions(v)
	return nil
}

func replaceLink(link, dir string) error {
	target, err := filepath.Rel(Prefix(), dir)
	if err != nil {
		return fmt.Errorf("version link path: %w", err)
	}
	tmp := link + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("create version link: %w", err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace version link: %w", err)
	}
	return syncPrefix()
}

func syncPrefix() error {
	f, err := os.Open(Prefix())
	if err != nil {
		return fmt.Errorf("open %s: %w", Prefix(), err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", Prefix(), err)
	}
	return nil
}

func linkedVersionDir(link string) (string, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("read version link: %w", err)
	}
	if filepath.IsAbs(target) {
		return target, nil
	}
	return filepath.Join(Prefix(), target), nil
}
