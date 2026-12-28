package leases

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

const (
	endedFolder = "leases-ended"
	endedTemp   = ".ended-*.tmp"
)

// Ended identifies a lease even after the pool gives its alias out again.
type Ended struct {
	Alias        string    `json:"alias"`
	Pool         string    `json:"pool"`
	Branch       string    `json:"branch"`
	Repo         string    `json:"repo"`
	State        string    `json:"state"`
	At           time.Time `json:"at"`
	AcquiredAt   string    `json:"acquiredAt"`
	Why          string    `json:"why,omitempty"`
	For          string    `json:"for,omitempty"`
	Untold       []string  `json:"untold,omitempty"`
	Hosts        []string  `json:"hosts,omitempty"`
	StableNumber int       `json:"stableNumber,omitempty"`
}

func endedFile(e Ended) string {
	return endedFolder + "/" + fmt.Sprintf("%s.%d.json", e.Alias, e.At.UnixNano())
}

// EndedList reads history newest first, including entries due for pruning.
// A leading dot hides unfinished writes because no alias starts with one.
func EndedList(dir state.Dir) []Ended {
	entries, err := disk.List(dir, endedFolder)
	if err != nil {
		return nil
	}
	var history []Ended
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		var ended Ended
		raw, err := disk.Read(dir, endedFolder+"/"+entry.Name())
		if err == nil && json.Unmarshal(raw, &ended) == nil && platform.ValidateLeaseAlias(ended.Alias) == nil {
			history = append(history, ended)
		}
	}
	slices.SortFunc(history, func(a, b Ended) int { return b.At.Compare(a.At) })
	return history
}

// LatestEnded answers which lease ended last under alias.
func LatestEnded(dir state.Dir, alias string) (Ended, bool) {
	if platform.ValidateLeaseAlias(alias) == nil {
		for _, ended := range EndedList(dir) {
			if ended.Alias == alias {
				return ended, true
			}
		}
	}
	return Ended{}, false
}

// KeepEnded records the end under the hold that removed the lease.
// Pruning covers all aliases even if the write fails.
func (h *Held) KeepEnded(end func() Ended, expired func(time.Time) bool) error {
	if err := disk.Folder(h.dir, endedFolder, 0o700); err != nil {
		return err
	}
	err := h.writeEnded(end())
	for _, old := range EndedList(h.dir) {
		if expired(old.At) {
			err = errors.Join(err, disk.Remove(h.dir, endedFile(old)))
		}
	}
	return err
}

// ChangeEnded takes the alias's record lock before looking up the acquisition.
// The result says whether the callback chose to write, even if the write fails.
func ChangeEnded(dir state.Dir, alias, acquiredAt string, change func(*Ended) bool) (bool, error) {
	held, err := Hold(dir, alias)
	if err != nil {
		return false, err
	}
	defer held.Release()
	for _, ended := range EndedList(dir) {
		if ended.Alias == alias && ended.AcquiredAt == acquiredAt {
			if !change(&ended) {
				return false, nil
			}
			return true, held.writeEnded(ended)
		}
	}
	return false, nil
}

// writeEnded uses the active record's hold for both a drop and a later edit.
func (h *Held) writeEnded(e Ended) error {
	if e.Alias != h.alias {
		return fmt.Errorf("ended lease %q differs from held alias %q", e.Alias, h.alias)
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return disk.Replace(h.dir, endedFile(e), data, disk.Form{File: 0o600, Temp: endedTemp})
}
