package leases

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

const conversationFolder = "lease-sessions"

// Conversation identifies one process that took or reused a lease under an alias.
type Conversation struct {
	AcquiredAt string `json:"acquiredAt"` // The alias can name a different lease later.
	PID        int    `json:"pid"`
	Start      string `json:"start,omitempty"`
	At         string `json:"at"` // When the acquire answered.
	Reused     bool   `json:"reused"`
	Serving    string `json:"serving,omitempty"`
}

// PrepareConversations drops other holdings. A failed removal still leaves the folder ready for a new answer.
func PrepareConversations(dir state.Dir, alias, acquiredAt string) (ready bool, err error) {
	folder := filepath.Join(conversationFolder, alias)
	if err := disk.Folder(dir, folder, 0o700); err != nil {
		return false, err
	}
	return true, removeConversations(dir, folder, func(at string) bool { return at != acquiredAt })
}

// RecordConversation keeps the acquirer's first answer on reuse in the folder that PrepareConversations made.
func RecordConversation(dir state.Dir, alias string, c Conversation) error {
	name := filepath.Join(conversationFolder, alias, strconv.Itoa(c.PID)+suffix)
	kept, found, readErr := readConversation(dir, name)
	if found && kept.AcquiredAt == c.AcquiredAt && !kept.Reused {
		c.Reused, c.At = false, kept.At
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return errors.Join(readErr, disk.Replace(dir, name, raw, disk.Form{File: 0o600, Temp: ".conversation-*.tmp"}))
}

// Conversations returns readable records in order of the PID in each record.
// Release by ID can hold the group and key locks here.
func Conversations(dir state.Dir, alias string) ([]Conversation, error) {
	var out []Conversation
	err := walkConversations(dir, filepath.Join(conversationFolder, alias), func(_ string, c Conversation) error {
		out = append(out, c)
		return nil
	})
	slices.SortFunc(out, func(a, b Conversation) int { return a.PID - b.PID })
	return out, err
}

// ForgetConversations leaves the next lease under the same alias alone.
func ForgetConversations(dir state.Dir, alias, acquiredAt string) error {
	folder := filepath.Join(conversationFolder, alias)
	err := removeConversations(dir, folder, func(at string) bool { return at == acquiredAt })
	return errors.Join(err, disk.Remove(dir, folder))
}

func removeConversations(dir state.Dir, folder string, remove func(string) bool) error {
	return walkConversations(dir, folder, func(name string, c Conversation) error {
		if remove(c.AcquiredAt) {
			return disk.Remove(dir, name)
		}
		return nil
	})
}

func walkConversations(dir state.Dir, folder string, visit func(string, Conversation) error) error {
	entries, err := disk.List(dir, folder)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		name := filepath.Join(folder, entry.Name())
		c, found, err := readConversation(dir, name)
		if found {
			err = visit(name, c)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func readConversation(dir state.Dir, name string) (c Conversation, found bool, err error) {
	raw, err := disk.Read(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, false, err
	}
	return c, c.PID > 0, nil
}
