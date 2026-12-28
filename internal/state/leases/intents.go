package leases

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

const intentsFolder = "lease-intents"

// Intent keeps the secret needed to replay a reservation if its writer dies before recording the lease.
type Intent struct {
	Pool          string `json:"pool"`
	PoolServiceID string `json:"poolServiceId"`
	KeyLock       string `json:"keyLock"`
	Key           string `json:"key"`
	StartedAt     string `json:"startedAt"`

	dir  state.Dir
	name string
}

// IntentWriteError distinguishes a failed write from a failure to prepare the intent.
type IntentWriteError struct{ Err error }

func (e *IntentWriteError) Error() string { return e.Err.Error() }
func (e *IntentWriteError) Unwrap() error { return e.Err }

// CreateIntent runs under the acquire's key lock. The filename is independent of the secret.
func CreateIntent(dir state.Dir, pool, serviceID, keyLock string, now time.Time) (Intent, error) {
	var key [16]byte
	var name [8]byte
	if _, err := rand.Read(key[:]); err != nil {
		return Intent{}, fmt.Errorf("make a reservation key: %w", err)
	}
	if _, err := rand.Read(name[:]); err != nil {
		return Intent{}, fmt.Errorf("name the reservation's intent: %w", err)
	}
	in := Intent{Pool: pool, PoolServiceID: serviceID, KeyLock: filepath.Base(keyLock),
		Key: hex.EncodeToString(key[:]), StartedAt: now.UTC().Format(time.RFC3339Nano),
		dir: dir, name: intentsFolder + "/" + hex.EncodeToString(name[:]) + suffix}
	if err := disk.Folder(dir, intentsFolder, 0o700); err != nil {
		return Intent{}, fmt.Errorf("create %s: %w", disk.Path(dir, intentsFolder), err)
	}
	data, err := json.Marshal(in)
	if err != nil {
		return Intent{}, fmt.Errorf("encode the reservation's intent: %w", err)
	}
	if err := disk.Create(dir, in.name, data, disk.Form{File: 0o600}); err != nil {
		return Intent{}, &IntentWriteError{Err: err}
	}
	return in, nil
}

// Intents lists readable reservations in filename order before the sweep tries each writer's key.
func Intents(dir state.Dir, pool string) ([]Intent, error) {
	entries, err := disk.List(dir, intentsFolder)
	if err != nil {
		return nil, err
	}
	var out []Intent
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		in, ok := readIntent(dir, intentsFolder+"/"+e.Name())
		if ok && in.Pool == pool {
			out = append(out, in)
		}
	}
	return out, nil
}

func readIntent(dir state.Dir, name string) (Intent, bool) {
	raw, err := disk.Read(dir, name)
	var in Intent
	if err != nil || json.Unmarshal(raw, &in) != nil || in.Key == "" {
		return Intent{}, false
	}
	in.dir, in.name = dir, name
	return in, true
}

// Present rechecks readability under the key lock. Replay uses the original listing's key.
func (in Intent) Present() bool {
	_, ok := readIntent(in.dir, in.name)
	return ok
}

// Remove drops the listed file under its key lock once the caller settles the reservation.
func (in Intent) Remove() error {
	return disk.Remove(in.dir, in.name)
}
