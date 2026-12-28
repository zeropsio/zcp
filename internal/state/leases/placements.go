package leases

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
	"github.com/zeropsio/zcp/internal/topology"
)

const placementFolder = "lease-placements"

func placementFile(appID, repo, branch string) string {
	key := sha256.Sum256([]byte(appID + "\x00" + repo + "\x00" + branch))
	return fmt.Sprintf("%s/%x.json", placementFolder, key[:16])
}

// KeepPlacement saves the branch's start under the acquire's locks, before preparation.
func KeepPlacement(dir state.Dir, appID, repo, branch string, start topology.LeaseStart) error {
	data, err := json.Marshal(start)
	if err != nil {
		return err
	}
	if err := disk.Folder(dir, placementFolder, 0o700); err != nil {
		return err
	}
	name := placementFile(appID, repo, branch)
	return disk.Replace(dir, name, data, disk.Form{File: 0o600, Temp: path.Base(name) + ".tmp.*"})
}

// Placement reads the start under the opening's locks. An unreadable placement stops the opening.
func Placement(dir state.Dir, appID, repo, branch string) (start topology.LeaseStart, found bool, err error) {
	data, err := disk.Read(dir, placementFile(appID, repo, branch))
	if errors.Is(err, fs.ErrNotExist) {
		return start, false, nil
	}
	if err != nil {
		return start, false, err
	}
	err = json.Unmarshal(data, &start)
	return start, err == nil, err
}

// ForgetPlacement removes the start once HQ holds it, before the caller releases any opening locks.
func ForgetPlacement(dir state.Dir, appID, repo, branch string) error {
	err := disk.Remove(dir, placementFile(appID, repo, branch))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
