package update

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Store is the in-place updater's store in a Mate container, ~/.zcp/zcp (design §2.1): versions/<v>/zcp,
// the last-good link to one of them, update.json and requests/. It survives a container restart; a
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

// WriteRecord writes update.json (temp, fsync, rename, fsync of the directory) before the side effect
// it names, so the disk always names a state the next run can finish (INV6).
func (s Store) WriteRecord(r Record) error {
	r.Schema = RecordSchema
	body, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode update record: %w", err)
	}
	return WriteFileAtomic(s.RecordPath(), append(body, '\n'), 0o600)
}

// LastGood is the version last-good names, "" when the store holds none (before birth or crossing).
func (s Store) LastGood() string {
	target, err := os.Readlink(s.LastGoodLink())
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// Link points last-good at version v (temp link, rename, fsync of the directory).
func (s Store) Link(v string) error {
	if _, err := os.Stat(s.Binary(v)); err != nil {
		return fmt.Errorf("link last-good to %s: %w", v, err)
	}
	tmp := s.LastGoodLink() + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("versions", v), tmp); err != nil {
		return fmt.Errorf("link last-good to %s: %w", v, err)
	}
	if err := os.Rename(tmp, s.LastGoodLink()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("link last-good to %s: %w", v, err)
	}
	return syncDir(s.Dir)
}

// PlaceDev places a dev build of zcp, the binary at src that reads version v, in the store for a
// request to name: refused when v names a release (a dev build never takes a release's name, so the
// updater can tell it from one), is no plain name, or names a held version of other content.
func (s Store) PlaceDev(v, src string) error {
	if v == "" || IsRelease(v) || strings.ContainsAny(v, "/\\") || v == "." || v == ".." {
		return fmt.Errorf("a dev zcp names a version no release names, not %q (build it with eval/scripts/mate-dev-push.sh, which names it <describe>-dev.g<sha>.<build time>)", v)
	}
	held, err := os.ReadFile(s.Binary(v))
	if errors.Is(err, os.ErrNotExist) {
		return s.Place(v, src)
	}
	if err != nil {
		return fmt.Errorf("place dev zcp %s: %w", v, err)
	}
	placed, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("place dev zcp %s: %w", v, err)
	}
	if !bytes.Equal(held, placed) {
		return fmt.Errorf("the store holds another zcp named %s; build the dev zcp under a version of its own", v)
	}
	return nil
}

// Place copies the binary at src into the store as version v (temp, rename), unless it is there.
func (s Store) Place(v, src string) error {
	dst := s.Binary(v)
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("place zcp %s: %w", v, err)
	}
	defer in.Close()
	return writeAtomicFrom(dst, in, 0o755)
}

// Seed makes the store hold the running binary as last-good when it holds none: the birth and the
// crossing (design Part 5). A store that already names a last-good is left as it is.
func (s Store) Seed(binary, version string) error {
	if s.LastGood() != "" {
		return nil
	}
	if err := s.Place(version, binary); err != nil {
		return err
	}
	return s.Link(version)
}

// Prune removes every version but last-good and keep.
func (s Store) Prune(keep string) {
	entries, err := os.ReadDir(filepath.Join(s.Dir, "versions"))
	if err != nil {
		return
	}
	lastGood := s.LastGood()
	for _, e := range entries {
		if e.Name() != lastGood && e.Name() != keep {
			_ = os.RemoveAll(filepath.Join(s.Dir, "versions", e.Name()))
		}
	}
}

// RequestSchema is the shape of a request file this binary reads and writes.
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

// AddRequest writes one request file (temp, rename); the caller then starts zcp-update.service.
func (s Store) AddRequest(what, to string, force bool) error {
	if what == WhatZCP {
		what = ""
	}
	body, err := json.Marshal(Request{Schema: RequestSchema, What: what, To: to, Force: force, At: time.Now().UTC()})
	if err != nil {
		return fmt.Errorf("encode update request: %w", err)
	}
	name := fmt.Sprintf("%d-%d.json", time.Now().UnixNano(), os.Getpid())
	return WriteFileAtomic(filepath.Join(s.requestsDir(), name), body, 0o600)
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

// WriteFileAtomic writes body to path through a temp file in its directory, fsynced and renamed, then
// fsyncs the directory: a reader sees the old file or the new one, never part of one.
func WriteFileAtomic(path string, body []byte, mode os.FileMode) error {
	return writeAtomicFrom(path, strings.NewReader(string(body)), mode)
}

func writeAtomicFrom(path string, src io.Reader, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	_, werr := io.Copy(tmp, src)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}

// Due is the one rule for the build the updater offers over a part's last-good, the same for zcp
// and the Mate (docs/spec-mate.md §2.1a): a dev build is kept only under an active dev pin, and a
// request under that pin places any build; otherwise only a release is offered, and the newest
// release replaces a last-good that is older or no release at all. A version marked failed or
// already last-good is never offered.
func Due(want, lastGood, failed string, requested, pinned bool) bool {
	switch {
	case want == "" || want == lastGood || want == failed:
		return false
	case requested && pinned:
		return true // the pin's holder places a build
	case !IsRelease(want):
		return false // only a release is offered without the pin's request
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
