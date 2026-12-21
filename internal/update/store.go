package update

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Store is the in-place updater's store in a Mate container, ~/.zcp/zcp (design §2.1): versions/<v>/zcp,
// the last-good link to one of them, update.json and requests/. This zcp only reads what an older zcp
// left there: the exec rule and the crossing to the release loader. It survives a container restart; a
// redeploy or a disabled Mate loses it, and the next init is a birth.
type Store struct{ Dir string }

// StoreAt is the store under home.
// MateHome is the home of the Mate container's user, where the store, the unit's ExecStart and
// install.sh's guard name it.
const MateHome = "/home/zerops"

// MateStore is the Mate container's store; its last-good marks a container that crossed to the
// in-place updater.
func MateStore() Store { return StoreAt(MateHome) }

// Crossed says this container's zcp is the store's: install.sh, `zcp update` and serve leave it to
// the updater.
func (s Store) Crossed() bool {
	_, err := os.Lstat(s.LastGoodLink())
	return err == nil
}

func StoreAt(home string) Store { return Store{Dir: filepath.Join(home, ".zcp", "zcp")} }

// RecordPath is update.json.
func (s Store) RecordPath() string { return filepath.Join(s.Dir, "update.json") }

// Binary is version v's zcp in the store.
func (s Store) Binary(v string) string { return filepath.Join(s.Dir, "versions", v, "zcp") }

// LastGoodLink names the version the judge last passed; zerops@mate and zcp-update.service run its zcp.
func (s Store) LastGoodLink() string { return filepath.Join(s.Dir, "last-good") }

// LastGoodBinary is the path both units' ExecStart names.
func (s Store) LastGoodBinary() string { return filepath.Join(s.LastGoodLink(), "zcp") }

func (s Store) requestsDir() string { return filepath.Join(s.Dir, "requests") }

// ErrNewerSchema is a store file written by a newer zcp than this one (design §2.6): never guessed at.
var ErrNewerSchema = errors.New("zcp was updated: restart this session")

// ReadRecord reads update.json; a missing file is an idle record. A newer schema is ErrNewerSchema.
func (s Store) ReadRecord() (Record, error) {
	raw, err := os.ReadFile(s.RecordPath())
	if errors.Is(err, os.ErrNotExist) {
		return Record{Schema: RecordSchema, Phase: PhaseIdle}, nil
	}
	if err != nil {
		return Record{}, fmt.Errorf("read %s: %w", s.RecordPath(), err)
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, fmt.Errorf("read %s: %w", s.RecordPath(), err)
	}
	if r.Schema > RecordSchema {
		return Record{}, fmt.Errorf("%s has schema %d, this zcp reads %d: %w", s.RecordPath(), r.Schema, RecordSchema, ErrNewerSchema)
	}
	if r.Phase == "" {
		r.Phase = PhaseIdle
	}
	return r, nil
}

// LastGood is the version last-good names, "" when the store holds none (before birth or crossing).
func (s Store) LastGood() string {
	target, err := os.Readlink(s.LastGoodLink())
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// RequestSchema is the newest shape of a request file this binary reads.
const RequestSchema = 1

// Request asks the updater for a run; To names a zcp version to offer (a test prerelease), "" the
// newest. Force is an operator's forced update: the drain does not wait for the Mate's work to end.
type Request struct {
	Schema int       `json:"schema"`
	What   string    `json:"what,omitempty"` // WhatMate for a Mate build To names; "" is zcp
	To     string    `json:"to,omitempty"`
	Force  bool      `json:"force,omitempty"`
	At     time.Time `json:"at"`
}

// Requests reads every request file, oldest first, with its path; an unreadable or newer one is still
// a request for a run, naming no version.
func (s Store) Requests() ([]string, []Request) {
	entries, err := os.ReadDir(s.requestsDir())
	if err != nil {
		return nil, nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	paths := make([]string, 0, len(names))
	reqs := make([]Request, 0, len(names))
	for _, n := range names {
		p := filepath.Join(s.requestsDir(), n)
		var r Request
		if raw, err := os.ReadFile(p); err == nil && json.Unmarshal(raw, &r) == nil && r.Schema <= RequestSchema {
			reqs = append(reqs, r)
		} else {
			reqs = append(reqs, Request{})
		}
		paths = append(paths, p)
	}
	return paths, reqs
}

// Due is the one rule for the build that replaces a part's last-good, the same for zcp and the Mate
// (docs/spec-mate.md §2.1a): a dev build is kept only under an active dev pin; only a release is
// offered, and the newest release replaces a last-good that is older or no release at all. A version
// marked failed or already last-good is never offered.
func Due(want, lastGood, failed string, pinned bool) bool {
	switch {
	case want == "" || want == lastGood || want == failed:
		return false
	case !IsRelease(want):
		return false // only a release is offered
	case pinned && !IsRelease(lastGood):
		return false // the pin keeps the dev build it holds
	}
	return !IsRelease(lastGood) || Newer(want, lastGood)
}

// Newer says release a is newer than release b; anything that is no release (a dev build, "") is
// newer than nothing and nothing is newer than it: Due, not Newer, says when a release replaces one.
func Newer(a, b string) bool {
	pa, ok := releaseParts(a)
	if !ok {
		return false
	}
	pb, ok := releaseParts(b)
	if !ok {
		return b == ""
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

// BootID names this container boot: the kernel's boot id and the start time of the container's init,
// so a container restart on the same host names a new boot (INV4).
func BootID() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	stat, _ := os.ReadFile("/proc/1/stat")
	start := ""
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 {
		if f := strings.Fields(string(stat[i+1:])); len(f) > 19 {
			start = f[19] // field 22, starttime: fields after ")" begin at field 3
		}
	}
	return strings.TrimSpace(string(id)) + "/" + start
}
