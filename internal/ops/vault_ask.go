package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// VaultAsk is an ask a request opened in Mate (docs/spec-mate.md §5.8):
// Mate's engine keeps it open until the person saves or declines it, and
// keys it by the call that asked, so a second request for the same key and
// vault would open a second prompt. zcp keeps this record of its own to
// refuse that second request while the ask is open, and a declined one's until
// the agent asks again on purpose. It holds the key, the
// vault, when it was asked and the row the vault held under the key then —
// never a value.
type VaultAsk struct {
	Key             string          `json:"key"`
	Label           string          `json:"label"`
	Scope           EnvRequestScope `json:"scope"`
	ServiceHostname string          `json:"serviceHostname,omitempty"`
	AskedAt         time.Time       `json:"askedAt"`
	HeldID          string          `json:"heldId,omitempty"`
	HeldChanged     time.Time       `json:"heldChanged,omitzero"`
	// DeclinedAt is when the person declined it, as the Mate's server told
	// (DeclineVaultAsk); zero while it is open.
	DeclinedAt time.Time `json:"declinedAt,omitzero"`
}

// vaultAsksDir holds one record per open ask, by key and vault.
const vaultAsksDir = "vault-asks"

// NewVaultAsk is the record of the ask a request's answer opens, at now.
func NewVaultAsk(req *EnvRequestResult, now time.Time) VaultAsk {
	return VaultAsk{
		Key: req.Key, Label: req.Label, Scope: req.Scope, ServiceHostname: req.ServiceHostname,
		AskedAt: now.UTC(), HeldID: req.HeldID, HeldChanged: req.HeldChanged,
	}
}

// AnsweredBy reports whether the vault, as req read it, holds the key written
// since the ask: a row where there was none, another row (a set replaces the
// row), or the held row changed since (a value replaced in place keeps its
// id). The person saved it, or the agent set it — either way the ask is done.
func (a VaultAsk) AnsweredBy(req *EnvRequestResult) bool {
	if req.HeldID == "" {
		return false
	}
	return a.HeldID == "" || req.HeldID != a.HeldID || req.HeldChanged.After(a.HeldChanged)
}

// vaultAskPath is the record of the ask for req's key in req's vault. A key
// is letters, digits and `_`, a hostname letters and digits, so the name is
// a plain file name.
func vaultAskPath(stateDir string, req *EnvRequestResult) string {
	name := "shared." + req.Key + ".json"
	if req.Scope == EnvRequestScopeService {
		name = "service." + req.ServiceHostname + "." + req.Key + ".json"
	}
	return filepath.Join(stateDir, vaultAsksDir, name)
}

// ReadVaultAsk returns the open ask for req's key and vault; found is false
// when there is none. A record that does not parse is no record: it is
// removed.
func ReadVaultAsk(stateDir string, req *EnvRequestResult) (ask VaultAsk, found bool, err error) {
	path := vaultAskPath(stateDir, req)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return VaultAsk{}, false, nil
	}
	if err != nil {
		return VaultAsk{}, false, fmt.Errorf("read the open ask: %w", err)
	}
	ask, ok := parseVaultAsk(data, req.Key)
	if !ok {
		_ = os.Remove(path)
	}
	return ask, ok, nil
}

// SharedAsks are the asks recorded for the project's vault, by key: the open
// and the declined ones. One a person answered since stays recorded until the
// next request for its key, so a reader drops those the project holds.
func SharedAsks(stateDir string) ([]VaultAsk, error) {
	paths, err := filepath.Glob(filepath.Join(stateDir, vaultAsksDir, "shared.*.json"))
	if err != nil {
		return nil, fmt.Errorf("list the open asks: %w", err)
	}
	var asks []VaultAsk
	for _, path := range paths {
		key := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "shared."), ".json")
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the open ask: %w", err)
		}
		if ask, ok := parseVaultAsk(data, key); ok {
			asks = append(asks, ask)
		}
	}
	return asks, nil
}

// parseVaultAsk decodes a record of the ask for key; ok is false for one
// that does not parse or names another key.
func parseVaultAsk(data []byte, key string) (VaultAsk, bool) {
	var ask VaultAsk
	if json.Unmarshal(data, &ask) != nil || ask.Key != key {
		return VaultAsk{}, false
	}
	return ask, true
}

// ClaimVaultAsk records ask as the open ask for its key and vault, unless one
// is recorded already: then claimed is false, held is that one, and nothing
// is recorded. The record is written whole beside the target and hard-linked
// into place, so a reader never sees half of one and two requests racing for
// one key claim it once.
func ClaimVaultAsk(stateDir string, req *EnvRequestResult, ask VaultAsk) (held VaultAsk, claimed bool, err error) {
	path := vaultAskPath(stateDir, req)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return VaultAsk{}, false, fmt.Errorf("create the open asks directory: %w", err)
	}
	data, err := json.Marshal(ask)
	if err != nil {
		return VaultAsk{}, false, fmt.Errorf("encode the open ask: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.*")
	if err != nil {
		return VaultAsk{}, false, fmt.Errorf("create the open ask: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return VaultAsk{}, false, fmt.Errorf("write the open ask: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return VaultAsk{}, false, fmt.Errorf("close the open ask: %w", err)
	}
	// A record that does not parse is removed on read, so the link is tried
	// once more.
	for range 2 {
		linkErr := os.Link(tmpPath, path)
		if linkErr == nil {
			return VaultAsk{}, true, nil
		}
		if !errors.Is(linkErr, fs.ErrExist) {
			return VaultAsk{}, false, fmt.Errorf("record the open ask: %w", linkErr)
		}
		held, found, err := ReadVaultAsk(stateDir, req)
		if err != nil || found {
			return held, false, err
		}
	}
	return VaultAsk{}, false, fmt.Errorf("record the open ask: %s keeps a record that does not parse", path)
}

// DeclineVaultAsk records the person's decline, made at the time at, of the
// ask for req's key and vault. False when no ask was open then: none is recorded, it is declined
// already, or the agent asked anew since, which the decline does not answer.
func DeclineVaultAsk(stateDir string, req *EnvRequestResult, at time.Time) (bool, error) {
	if err := validateRequestKey(req.Key); err != nil {
		return false, err
	}
	ask, found, err := ReadVaultAsk(stateDir, req)
	if err != nil || !found || !ask.DeclinedAt.IsZero() || ask.AskedAt.After(at) {
		return false, err
	}
	ask.DeclinedAt = at.UTC()
	data, err := json.Marshal(ask)
	if err != nil {
		return false, fmt.Errorf("encode the declined ask: %w", err)
	}
	path := vaultAskPath(stateDir, req)
	tmp := path + ".declined"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false, fmt.Errorf("record the declined ask: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, fmt.Errorf("record the declined ask: %w", err)
	}
	return true, nil
}

// ForgetVaultAsk removes the record of the ask for req's key and vault: it
// was answered, or the agent asks again after a decline.
func ForgetVaultAsk(stateDir string, req *EnvRequestResult) error {
	if err := os.Remove(vaultAskPath(stateDir, req)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("forget the open ask: %w", err)
	}
	return nil
}
