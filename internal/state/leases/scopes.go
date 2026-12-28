package leases

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

const scopeFolder = folder + "/pools"

var scopePoolName = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

// A scope names the host and optional port. It never contains the pool's token.
type tokenScope struct {
	Scope string `json:"scope"`
}

func scopeFile(dir state.Dir, pool string) (string, error) {
	if dir.None() || !scopePoolName.MatchString(pool) {
		return "", errors.New("no state directory or an unusable pool name")
	}
	return scopeFolder + "/" + pool + ".token-scope.json", nil
}

// TokenScope reads the host as recorded. The checkout decides whether its helper can match it.
func TokenScope(dir state.Dir, pool string) (string, error) {
	name, err := scopeFile(dir, pool)
	if err != nil {
		return "", err
	}
	data, err := disk.Read(dir, name)
	if err != nil {
		return "", err
	}
	var rec tokenScope
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", err
	}
	return rec.Scope, nil
}

// StoreTokenScope follows a successful checkout under its lease key. Different keys can share a pool.
func StoreTokenScope(dir state.Dir, pool, scope string) error {
	name, err := scopeFile(dir, pool)
	if err != nil {
		return err
	}
	if err := disk.Folder(dir, scopeFolder, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", disk.Path(dir, scopeFolder), err)
	}
	data, err := json.Marshal(tokenScope{Scope: scope})
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := disk.Replace(dir, name, data, disk.Form{File: 0o600, Temp: path.Base(name) + ".tmp.*"}); err != nil {
		return fmt.Errorf("token scope of %s: %w", pool, err)
	}
	return nil
}
