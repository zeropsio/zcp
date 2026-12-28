package leases

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"strconv"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// HeldAliases serializes the installers of the SSH lease aliases.
type HeldAliases struct {
	dir     state.Dir
	release func()
}

// HoldAliases waits for the kernel to grant the lock, without a deadline.
// The caller reads the leases only after taking the lock and holds it through installation.
func HoldAliases(dir state.Dir, waits func()) (*HeldAliases, error) {
	if !KeysSupported {
		return &HeldAliases{dir: dir, release: func() {}}, nil
	}
	if err := aliasesFolder(dir); err != nil {
		return nil, err
	}
	release, err := disk.TakeWithin(dir, folder+"/.aliases.lock", disk.Lock{
		File: 0o600, For: disk.Always, Waits: waits,
	})
	if err != nil {
		return nil, err
	}
	return &HeldAliases{dir: dir, release: release}, nil
}

// Release lets the next installer read the leases.
func (h *HeldAliases) Release() { h.release() }

// Stage writes the validated text under the alias lock, outside SSH's include directory.
// The caller removes the private file before releasing the lock.
func (h *HeldAliases) Stage(content string) (path string, remove func() error, err error) {
	if err := aliasesFolder(h.dir); err != nil {
		return "", nil, err
	}
	// Match CreateTemp's decimal suffix and retry only a name collision.
	const prefix = folder + "/.aliases-"
	for range 10000 {
		var random [4]byte
		_, _ = rand.Read(random[:])
		name := prefix + strconv.FormatUint(uint64(binary.LittleEndian.Uint32(random[:])), 10) + ".conf"
		err := disk.Create(h.dir, name, []byte(content), disk.Form{File: 0o600})
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return disk.Path(h.dir, name), nil, err
		}
		return disk.Path(h.dir, name), func() error { return disk.Remove(h.dir, name) }, nil
	}
	return "", nil, fmt.Errorf("no free name for the lease aliases: %w", fs.ErrExist)
}

func aliasesFolder(dir state.Dir) error {
	return disk.Folder(dir, folder, 0o700)
}
