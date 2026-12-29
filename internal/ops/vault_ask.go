package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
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
	// AnsweredAt is when its vault was seen to answer it; the record stays,
	// because the ask's card may still ask whether it was (zcp ask held).
	AnsweredAt time.Time `json:"answeredAt,omitzero"`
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
	if !a.AnsweredAt.IsZero() {
		return true
	}
	// A vault read before the ask was made shows an older value, which may be another row.
	if req.HeldID == "" || !a.AskedAt.Before(req.readAt) {
		return false
	}
	return a.HeldID == "" || req.HeldID != a.HeldID || req.HeldChanged.After(a.HeldChanged)
}

// environmentPattern is a project's id as a plain folder name.
var environmentPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// IsEnvironmentID reports whether id can name the folder of an environment's asks.
func IsEnvironmentID(id string) bool { return environmentPattern.MatchString(id) }

// vaultAskPath is the record of the ask for req's key in req's vault. A key
// is letters, digits and `_`, a hostname letters and digits, so the name is
// a plain file name. An ask for a stage or production lies in a folder of its
// project, which recordedAsks does not list among the Mate's own.
func vaultAskPath(stateDir string, req *EnvRequestResult) string {
	name := "shared." + req.Key + ".json"
	if req.Scope == EnvRequestScopeService {
		name = "service." + req.ServiceHostname + "." + req.Key + ".json"
	}
	return filepath.Join(stateDir, vaultAsksDir, req.Environment, name)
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
// and the declined ones. One a person answered since is left out only once
// that was seen (MarkVaultAskAnswered), so a reader drops those the project holds.
func SharedAsks(stateDir string) ([]VaultAsk, error) {
	asks, err := recordedAsks(stateDir, "shared.*.json")
	return slices.DeleteFunc(asks, func(ask VaultAsk) bool { return !ask.AnsweredAt.IsZero() }), err
}

// recordedAsks are the asks recorded in the files names matches, by name. A
// key holds no dot, so it is the last part of its file's name (vaultAskPath).
func recordedAsks(stateDir, names string) ([]VaultAsk, error) {
	paths, err := filepath.Glob(filepath.Join(stateDir, vaultAsksDir, names))
	if err != nil {
		return nil, fmt.Errorf("list the open asks: %w", err)
	}
	var asks []VaultAsk
	for _, path := range paths {
		key := strings.TrimPrefix(filepath.Ext(strings.TrimSuffix(path, ".json")), ".")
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

// OpenAsks are the asks that still wait on the person, in every vault: not
// declined, and their vault, read now, does not hold the key written since.
// One it does hold is answered, and its record says so. An ask whose vault
// was not read is left out: whether it waits is not known.
func OpenAsks(ctx context.Context, client platform.Client, projectID, stateDir string) []VaultAsk {
	recorded, _ := recordedAsks(stateDir, "*.json")
	var open []VaultAsk
	for _, ask := range recorded {
		if !ask.DeclinedAt.IsZero() || !ask.AnsweredAt.IsZero() {
			continue
		}
		req, err := EnvRequest(ctx, client, projectID, EnvRequestInput{
			Hostname: ask.ServiceHostname, Project: ask.Scope == EnvRequestScopeShared, Key: ask.Key, Label: ask.Label, Why: "an ask read again",
		})
		if err != nil {
			continue
		}
		if !ask.AnsweredBy(req) {
			open = append(open, ask)
			continue
		}
		MarkVaultAskAnswered(stateDir, req, ask)
	}
	return open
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

// lockVaultAsks takes the lock under which a recorded ask is compared and
// rewritten or removed, so no process settles one asked anew by what it read
// of the one before.
func lockVaultAsks(stateDir string) (func(), error) {
	dir := filepath.Join(stateDir, vaultAsksDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create the open asks directory: %w", err)
	}
	return lockDir(dir)
}

// MarkVaultAskAnswered records that the vault of req answered ask, unless the
// agent asked anew since ask was read. A failed write leaves it to the next read.
func MarkVaultAskAnswered(stateDir string, req *EnvRequestResult, ask VaultAsk) {
	unlock, err := lockVaultAsks(stateDir)
	if err != nil {
		return
	}
	defer unlock()
	now, found, err := ReadVaultAsk(stateDir, req)
	if err != nil || !found || !now.AskedAt.Equal(ask.AskedAt) || !now.AnsweredAt.IsZero() {
		return
	}
	now.AnsweredAt = time.Now().UTC()
	_ = rewriteVaultAsk(stateDir, req, now)
}

// DeclineVaultAsk records the person's decline of the ask for req's key and
// vault whose card opened at the time opened. False when that ask is not open:
// none is recorded, it is declined already, or the agent asked anew after the
// card opened, whatever the time the person pressed. An environment's ask with
// no record was not recorded when its card opened, since nothing takes one
// away: its decline is recorded all the same.
func DeclineVaultAsk(stateDir string, req *EnvRequestResult, opened time.Time) (bool, error) {
	if err := validateRequestKey(req.Key); err != nil {
		return false, err
	}
	unlock, err := lockVaultAsks(stateDir)
	if err != nil {
		return false, fmt.Errorf("record the declined ask: %w", err)
	}
	defer unlock()
	ask, found, err := ReadVaultAsk(stateDir, req)
	if err != nil {
		return false, fmt.Errorf("record the declined ask: %w", err)
	}
	if !found && req.Environment != "" {
		ask, found = NewVaultAsk(req, opened), true
		if err := os.MkdirAll(filepath.Dir(vaultAskPath(stateDir, req)), 0o755); err != nil {
			return false, fmt.Errorf("record the declined ask: %w", err)
		}
	}
	if !found || !ask.DeclinedAt.IsZero() || !ask.AnsweredAt.IsZero() || ask.AskedAt.Truncate(time.Millisecond).After(opened) {
		return false, nil
	}
	ask.DeclinedAt = time.Now().UTC()
	if err := rewriteVaultAsk(stateDir, req, ask); err != nil {
		return false, fmt.Errorf("record the declined ask: %w", err)
	}
	return true, nil
}

// rewriteVaultAsk puts ask in the place of the record of req's key and vault,
// under lockVaultAsks.
func rewriteVaultAsk(stateDir string, req *EnvRequestResult, ask VaultAsk) error {
	data, err := json.Marshal(ask)
	if err != nil {
		return fmt.Errorf("encode the ask: %w", err)
	}
	if err := atomicWriteFile(vaultAskPath(stateDir, req), data); err != nil {
		return fmt.Errorf("replace the ask: %w", err)
	}
	return nil
}

// ReplaceVaultAsk removes the record of ask, which the agent asks anew,
// unless another process asked anew since ask was read.
func ReplaceVaultAsk(stateDir string, req *EnvRequestResult, ask VaultAsk) error {
	unlock, err := lockVaultAsks(stateDir)
	if err != nil {
		return fmt.Errorf("forget the open ask: %w", err)
	}
	defer unlock()
	now, found, err := ReadVaultAsk(stateDir, req)
	if err != nil || !found || !now.AskedAt.Equal(ask.AskedAt) {
		return err
	}
	return removeVaultAsk(stateDir, req)
}

// ForgetVaultAsk removes the record of ask, which the agent takes back, unless
// it was declined or asked anew since ask was read.
func ForgetVaultAsk(stateDir string, req *EnvRequestResult, ask VaultAsk) error {
	unlock, err := lockVaultAsks(stateDir)
	if err != nil {
		return fmt.Errorf("forget the open ask: %w", err)
	}
	defer unlock()
	now, found, err := ReadVaultAsk(stateDir, req)
	if err != nil || !found || !now.AskedAt.Equal(ask.AskedAt) || !now.DeclinedAt.Equal(ask.DeclinedAt) {
		return err
	}
	return removeVaultAsk(stateDir, req)
}

func removeVaultAsk(stateDir string, req *EnvRequestResult) error {
	if err := os.Remove(vaultAskPath(stateDir, req)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("forget the open ask: %w", err)
	}
	return nil
}
