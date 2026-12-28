package leases

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

const checkoutFolder = "start-checkouts"

// Checkout identifies the files a conversation can bring into a lease after a start.
type Checkout struct {
	Repository string   `json:"repository"`
	AppID      string   `json:"appId"`
	Pools      []string `json:"pools"`
	Path       string   `json:"path"`
	Serving    string   `json:"serving,omitempty"`
	PID        int      `json:"pid"`
	Start      string   `json:"start,omitempty"`
}

// KeepCheckout makes the checkout available across processes.
func KeepCheckout(dir state.Dir, c Checkout) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	name := filepath.Join(checkoutFolder, c.Repository+suffix)
	if err := disk.Folder(dir, filepath.Dir(name), 0o700); err != nil {
		return err
	}
	return disk.Replace(dir, name, raw, disk.Form{File: 0o600, Temp: ".checkout-*.tmp"})
}

// FirstCheckout checks only eligible checkouts for staleness, in filename order.
// A stale record can have a different filename than its repository suggests.
func FirstCheckout(dir state.Dir, eligible, stale func(Checkout) bool) (Checkout, bool, error) {
	entries, err := disk.List(dir, checkoutFolder)
	if err != nil {
		return Checkout{}, false, err
	}
	var errs []error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		name := filepath.Join(checkoutFolder, entry.Name())
		raw, err := disk.Read(dir, name)
		var c Checkout
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !eligible(c) {
			continue
		}
		if stale(c) {
			if err := disk.Remove(dir, name); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		return c, true, errors.Join(errs...)
	}
	return Checkout{}, false, errors.Join(errs...)
}

// RemoveCheckout drops the repository's record when a start fails or a lease takes its files.
func RemoveCheckout(dir state.Dir, repository string) error {
	return disk.Remove(dir, filepath.Join(checkoutFolder, repository+suffix))
}
