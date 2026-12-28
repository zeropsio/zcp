// Package leases is what zcp remembers of the dev-pool leases it holds,
// .zcp/state/leases/<alias>.json, one file a lease. The orchestrator is the
// truth for a lease; the record is the only copy of its secret
// (docs/spec-workflows.md §8 DP-2).
package leases

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
	"github.com/zeropsio/zcp/internal/topology"
)

const (
	folder = "leases"
	suffix = ".json"
	locks  = "locks"
)

// recordForm: the record holds a secret, and an older zcp beside this one
// writes temporary files of its own.
var recordForm = disk.Form{Dir: 0o700, File: 0o600, Temp: ".lease-*.tmp"}

// recordLock is waited for a bounded time: its holder only reads, writes or
// removes one small file under it.
var recordLock = disk.Lock{Dir: 0o700, File: 0o600, For: 10 * time.Second, Every: 50 * time.Millisecond}

// UnreadError is a record that is there and tells nothing: it cannot be read,
// is no record, or names another lease than its file does. It may hold the only
// copy of a lease, so nobody takes it for a missing one.
type UnreadError struct {
	Path   string // the record's file
	Folder string // the folder it lies in
	Err    error
}

func (e *UnreadError) Error() string { return "read the lease record " + e.Path + ": " + e.Err.Error() }
func (e *UnreadError) Unwrap() error { return e.Err }

// All is every record by its file's name, or none: it stops at the first one
// that tells nothing, whose error is an *UnreadError.
func All(dir state.Dir) ([]Record, error) {
	var recs []Record
	for rec, err := range each(dir) {
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// each reads the records one by one, by their files' names. One removed between
// the listing and its read is gone.
func each(dir state.Dir) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		entries, err := disk.List(dir, folder)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				yield(Record{}, fmt.Errorf("read lease records: %w", err))
			}
			return
		}
		for _, e := range entries {
			alias, isRecord := strings.CutSuffix(e.Name(), suffix)
			if e.IsDir() || !isRecord {
				continue
			}
			rec, found, err := Read(dir, alias)
			if (found || err != nil) && !yield(rec, err) {
				return
			}
		}
	}
}

// Card is what a record tells anyone: every field but the secret, so an answer
// built from it cannot carry one (docs/spec-workflows.md §8 DP-3).
type Card struct {
	Alias, Pool, ContainerHostname string
	Branch, Repo                   string
	HQ                             *hq.RepoRef
	Task                           string
	// Start is nil too when HQ refused it.
	Start      *topology.LeaseStart
	AcquiredAt string
}

// Cards are the leases zcp's records tell of. A record that tells nothing, or
// the folder unread, tells of no lease: for the one who may not skip it, All.
func Cards(dir state.Dir) []Card {
	var cards []Card
	for r, err := range each(dir) {
		if err != nil {
			continue
		}
		card := Card{
			Alias: r.Alias(), Pool: r.PoolHostname, ContainerHostname: r.ContainerHostname, Branch: r.Branch, Repo: r.Repo,
			HQ: r.HQ, Task: r.Task, Start: r.Start, AcquiredAt: r.AcquiredAt,
		}
		if r.StartRefused {
			card.Start = nil
		}
		cards = append(cards, card)
	}
	return cards
}

// Read is the record of alias, false when there is none; its error is an
// *UnreadError. A read that decides a write or a removal is Held.Read.
func Read(dir state.Dir, alias string) (Record, bool, error) {
	raw, err := disk.Read(dir, recordFile(alias))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	var rec Record
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err == nil {
		err = rec.isOf(alias)
	}
	if err != nil {
		return Record{}, false, &UnreadError{Path: disk.Path(dir, recordFile(alias)), Folder: disk.Path(dir, folder), Err: err}
	}
	return rec, true, nil
}

// Held is one alias's record while no other zcp process on this state folder,
// and no other call of this one, writes or removes it. There is no write of a
// record without it.
type Held struct {
	dir     state.Dir
	alias   string
	release func() // nil once released
}

// Hold waits for alias's record at most ten seconds. The caller releases it.
func Hold(dir state.Dir, alias string) (*Held, error) {
	if err := mayName(dir, alias); err != nil {
		return nil, err
	}
	release, err := disk.TakeWithin(dir, locks+"/record-"+alias+".lock", recordLock)
	if err != nil {
		return nil, fmt.Errorf("lock the record of %s: %w", alias, err)
	}
	return &Held{dir: dir, alias: alias, release: release}, nil
}

// Release lets the next one hold the record; this hold does nothing any more.
func (h *Held) Release() {
	if h.release != nil {
		h.release()
		h.release = nil
	}
}

func (h *Held) holds() error {
	if h.release == nil {
		return fmt.Errorf("the record of %s is no longer held", h.alias)
	}
	return nil
}

// Read is the record, false when there is none.
func (h *Held) Read() (Record, bool, error) {
	if err := h.holds(); err != nil {
		return Record{}, false, err
	}
	return Read(h.dir, h.alias)
}

// Write puts rec in the record's place.
func (h *Held) Write(rec Record) error {
	if err := errors.Join(h.holds(), rec.isOf(h.alias)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	return disk.Replace(h.dir, recordFile(h.alias), data, recordForm)
}

// Remove takes the record away; one already gone is no error.
func (h *Held) Remove() error {
	if err := h.holds(); err != nil {
		return err
	}
	if err := disk.Remove(h.dir, recordFile(h.alias)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func recordFile(alias string) string { return folder + "/" + alias + suffix }

// mayName keeps an alias from naming a file outside the folder.
func mayName(dir state.Dir, alias string) error {
	switch {
	case dir.None():
		return disk.ErrNoFolder
	case platform.ValidateLeaseAlias(alias) != nil:
		return fmt.Errorf("alias %q is not <pool>-<number>", alias)
	}
	return nil
}
