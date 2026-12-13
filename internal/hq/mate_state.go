package hq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/runtime"
)

// MateStateSource is the Mate's state as HQ answers it now, the wake the
// Mate's server gives by replacing its state file, and what that file names.
// Nothing keeps an earlier answer.
type MateStateSource interface {
	Read(parts ...MatePart) MateRead
	Watch(context.Context) (<-chan struct{}, error)
	Named() MateStateNamed
}

// MateStatePath is the file the server replaces on each change of its link's
// standing and on each Preview build, merge, ended change, closed preview and
// wake HQ delivers (docs/mate-contract.md).
func MateStatePath() string {
	return filepath.Join(runtime.HomeDir(), ".zcp", "hq", "state.json")
}

// MateStateLockPath is held by the supervisor for the server's lifetime.
func MateStateLockPath() string { return filepath.Join(filepath.Dir(MateStatePath()), "state.lock") }

// mateStatePath is HQ's read of the Mate's state under its project key.
const mateStatePath = "/api/mate/state"

// mateStateAnswerBound is how long a read waits for HQ's answer once
// connected: the read stands between an agent's call and its answer, and
// HQ's state read holds its connection about a second at its median.
const mateStateAnswerBound = 20 * time.Second

type hqMateStateSource struct {
	client Client
	open   error
	file   string
}

// NewHQMateStateSource asks the HQ id names for the Mate's state over doer,
// each call once, and wakes on each replacement of file.
func NewHQMateStateSource(doer Doer, id Identity, file string) MateStateSource {
	client, err := Open(doer, id)
	return hqMateStateSource{client: client.Once().Bounded(hqConnectBound, mateStateAnswerBound), open: err, file: file}
}

func (s hqMateStateSource) Watch(ctx context.Context) (<-chan struct{}, error) {
	return WatchReplacedFile(ctx, s.file)
}

// Named is what the state file names as it stands now.
func (s hqMateStateSource) Named() MateStateNamed { return readMateStateNamed(s.file) }

// MateStateNamed is what one version of the Mate's state file names
// (docs/mate-contract.md): the IDs of the Preview
// builds, merges, ended changes and closed previews HQ delivered, and HQ's
// wakes of a change's previews, and whether a turn runs in the Mate (turn).
// merges is whether the file names merges at all: one without `merged` is a
// server's that names no merge, and one zcp cannot read names nothing it can
// rely on. wakes is whether it carries `wake` at all: only a server that can
// relay a wake writes the key. turns is whether it carries a `turn` zcp reads.
// unread is whether zcp could not read the file at all (Unread).
type MateStateNamed struct {
	builds, merged, ended, closed []string
	wake                          []MateWake
	deliveries                    []MateDelivery
	turn                          MateTurn
	chief                         *Chief
	merges, wakes, turns, chiefs  bool
	values                        bool
	unread                        bool
}

// Unread reports whether zcp could not read the file at all, absent or not
// JSON: it names nothing, not even that no wake waits.
func (n MateStateNamed) Unread() bool { return n.unread }

// Deliveries are the deliveries the file's `deliveries` carries with their
// values, in the order they arrived; ok is false when the file carries no
// `deliveries` zcp can read: a server that names delivered ids alone, whose
// deliveries zcp reads from HQ (Moved).
func (n MateStateNamed) Deliveries() (deliveries []MateDelivery, ok bool) {
	return n.deliveries, n.values
}

// Chief is the file's `chief`, the Chief value the Mate's server holds from
// its link (docs/mate-contract.md): nil for none. ok is false when the file
// carries none, and then only HQ says which Chief the Mate answers to.
func (n MateStateNamed) Chief() (chief *Chief, ok bool) { return n.chief, n.chiefs }

// MateTurn is the state file's `turn` (docs/mate-contract.md): whether a
// turn runs in the Mate now, and when that last changed.
type MateTurn struct {
	Running bool
	At      time.Time
}

// Turn is the file's `turn`; ok is false when it carries none zcp can read:
// a server that does not say whether a turn runs, whose dev pools never sleep
// (docs/spec-mate.md §2.8f).
func (n MateStateNamed) Turn() (turn MateTurn, ok bool) { return n.turn, n.turns }

// MateWake is one of HQ's `wake` deliveries the state file names: a person
// opened change #Number's asleep previews (docs/spec-mate.md §2.8e Sleep and
// wake).
type MateWake struct {
	Delivery string `json:"delivery"`
	Number   int    `json:"number"`
}

// WakesAfter are the wakes the file names whose delivery acted does not
// name, the latest last: each a person's press, acted on once at its
// delivery (docs/spec-mate.md §2.8e Sleep and wake). They are the one answer
// to which wakes the file names: its `wake` and the wakes of its
// `deliveries` when zcp reads them, each once. Either list alone can miss a
// wake: a server that names delivery ids alone writes no `deliveries`, and
// a wake 64 later deliveries pushed out of `deliveries` stays in `wake`.
func (n MateStateNamed) WakesAfter(acted map[string]bool) []MateWake {
	var wakes []MateWake
	seen := map[string]bool{}
	add := func(wake MateWake) {
		if !acted[wake.Delivery] && !seen[wake.Delivery] {
			seen[wake.Delivery] = true
			wakes = append(wakes, wake)
		}
	}
	delivered := map[string]bool{}
	for _, d := range n.deliveries {
		delivered[d.Delivery] = true
	}
	// A wake `deliveries` no longer carries came before every one it does.
	for _, wake := range n.wake {
		if !delivered[wake.Delivery] {
			add(wake)
		}
	}
	for _, d := range n.deliveries {
		if d.Type == DeliveryWake {
			add(MateWake{Delivery: d.Delivery, Number: d.Number})
		}
	}
	return wakes
}

// CarriesWake reports whether the file carries `wake`, empty or not: the
// Mate's server can then relay a wake, and only then may previews sleep.
func (n MateStateNamed) CarriesWake() bool { return n.wakes }

func readMateStateNamed(path string) MateStateNamed {
	raw, err := os.ReadFile(path)
	if err != nil {
		return MateStateNamed{unread: true}
	}
	var file struct {
		Builds []string    `json:"builds"`
		Merged *[]string   `json:"merged"`
		Ended  []string    `json:"ended"`
		Closed []string    `json:"closed"`
		Wake   *[]MateWake `json:"wake"`
		// Deliveries is read apart: one entry zcp cannot read leaves the
		// file's ids, which HQ answers, in force.
		Deliveries json.RawMessage `json:"deliveries"`
		Chief      json.RawMessage `json:"chief"`
		Turn       *struct {
			Running *bool  `json:"running"`
			At      string `json:"at"`
		} `json:"turn"`
	}
	if json.Unmarshal(raw, &file) != nil {
		return MateStateNamed{unread: true}
	}
	var named MateStateNamed
	if len(file.Deliveries) > 0 && json.Unmarshal(file.Deliveries, &named.deliveries) == nil && named.deliveries != nil {
		named.values = true
	} else {
		named.deliveries = nil
	}
	if file.Wake != nil {
		named.wake, named.wakes = *file.Wake, true
	}
	if len(file.Chief) > 0 && json.Unmarshal(file.Chief, &named.chief) == nil && (named.chief == nil || named.chief.ProjectID != "") {
		named.chiefs = true
	} else {
		named.chief = nil
	}
	if file.Turn != nil && file.Turn.Running != nil {
		if at, err := time.Parse(time.RFC3339Nano, file.Turn.At); err == nil {
			named.turn, named.turns = MateTurn{Running: *file.Turn.Running, At: at}, true
		}
	}
	if file.Merged == nil {
		return named
	}
	named.builds, named.merged, named.ended, named.closed, named.merges = file.Builds, *file.Merged, file.Ended, file.Closed, true
	return named
}

// ReadMateLink is the link's standing the state file at path names: `link`
// and `reason` (docs/mate-contract.md), both "" when there is no file or zcp
// cannot read it.
func ReadMateLink(path string) (link, reason string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var file struct {
		Link   string `json:"link"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &file) != nil {
		return "", ""
	}
	return file.Link, file.Reason
}

// Moved reports whether a replacement of the state file naming n asks HQ for
// the Mate's state. heard is what the file named at zcp's last read HQ
// answered, nil before one. A file that names no merges asks each time; any
// other asks when it names a Preview build, merge, ended change, closed
// preview or wake heard did not. Any other replacement asks nothing, a link's
// opening included: HQ keeps each delivery until the Mate acknowledges it and
// sends it on every later link, so one it could not hand over while the link
// was down arrives named.
func (n MateStateNamed) Moved(heard *MateStateNamed) bool {
	if !n.merges || heard == nil {
		return true
	}
	for _, ids := range [][2][]string{{n.builds, heard.builds}, {n.merged, heard.merged}, {n.ended, heard.ended}, {n.closed, heard.closed}, {wakeDeliveries(n.wake), wakeDeliveries(heard.wake)}} {
		for _, id := range ids[0] {
			if !slices.Contains(ids[1], id) {
				return true
			}
		}
	}
	return false
}

func wakeDeliveries(wakes []MateWake) []string {
	ids := make([]string, 0, len(wakes))
	for _, wake := range wakes {
		ids = append(ids, wake.Delivery)
	}
	return ids
}

// Read is HQ's answer now. HQ not answering is an UnavailableError cause,
// never an earlier state.
func (s hqMateStateSource) Read(parts ...MatePart) MateRead {
	if s.open != nil {
		return MateRead{Kind: MateUnreadable, Cause: s.open}
	}
	var raw json.RawMessage
	names := make([]string, len(parts))
	for i, part := range parts {
		names[i] = string(part)
	}
	path := mateStatePath + "?parts=" + strings.Join(names, ",")
	if err := s.client.call.json(context.Background(), http.MethodGet, path, s.client.authorization(), nil, &raw); err != nil {
		return MateRead{Kind: MateUnreadable, Cause: err}
	}
	read, err := decodeMateAnswer(raw, s.client.id.ProjectID, parts...)
	if err != nil {
		return MateRead{Kind: MateUnreadable, Cause: fmt.Errorf("hq %s: %w", mateStatePath, err)}
	}
	return read
}

func decodeMateAnswer(raw []byte, projectID string, parts ...MatePart) (MateRead, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return MateRead{}, errors.New("the answer must be an object")
	}
	mateRaw, ok := fields["mate"]
	if !ok {
		return MateRead{}, errors.New("mate is missing")
	}
	var required map[string]json.RawMessage
	if err := json.Unmarshal(mateRaw, &required); err != nil || required == nil {
		return MateRead{}, errors.New("mate must be an object")
	}
	state := MateState{asked: mateParts(parts)}
	if err := decodePart(required, "rev", &state.facts.Rev, true, false); err != nil {
		return MateRead{}, err
	}
	if err := decodePart(required, "projectId", &state.facts.ProjectID, true, false); err != nil {
		return MateRead{}, err
	}
	if state.asked[MatePartChief] {
		if err := decodePart(required, "chief", &state.facts.Chief, true, true); err != nil {
			return MateRead{}, err
		}
	}
	if state.facts.Rev < 0 {
		return MateRead{}, errors.New("mate.rev must not be negative")
	}
	if state.facts.ProjectID == "" || state.facts.ProjectID != projectID {
		return MateRead{}, errors.New("mate.projectId does not name this project")
	}
	if state.asked[MatePartChief] && state.facts.Chief != nil && state.facts.Chief.ProjectID == "" {
		return MateRead{}, errors.New("mate.chief.projectId must be a project ID")
	}
	decodeMateFacts(required, &state)
	return MateRead{Kind: MateHeard, state: state}, nil
}

func decodeMateFacts(fields map[string]json.RawMessage, state *MateState) {
	state.unread = make(map[string]error)
	decodeMateFact(state, fields, "appId", &state.facts.AppID, true, true)
	decodeMateFact(state, fields, "repos", &state.facts.Repos, true, false)
	decodeMateFact(state, fields, "inventoryBranches", &state.facts.InventoryBranches, false, true)
	decodeMateFact(state, fields, "startCandidates", &state.facts.StartCandidates, false, true)
	decodeMateFact(state, fields, "newWorkStart", &state.facts.NewWorkStart, false, true)
	decodeMateFact(state, fields, "previewBuilds", &state.facts.PreviewBuilds, false, true)
	decodeMateFact(state, fields, "problems", &state.facts.Problems, false, true)
	decodeMateFact(state, fields, "mergeLimited", &state.facts.MergeLimited, false, false)
	decodeMateFact(state, fields, "name", &state.facts.Name, false, true)
	decodeMateFact(state, fields, "face", &state.facts.Face, false, true)
	decodeMateFact(state, fields, "standupRequestedBy", &state.facts.StandupRequestedBy, false, true)
	decodeMateFact(state, fields, "appName", &state.facts.AppName, false, true)
	decodeMateFact(state, fields, "production", &state.facts.Production, false, true)
	decodeMateFact(state, fields, "hasStage", &state.facts.HasStage, false, true)
	decodeMateFact(state, fields, "mates", &state.facts.Mates, false, true)

	var entries []json.RawMessage
	decodeMateFact(state, fields, "changes", &entries, true, false)
	state.facts.Changes = make([]MateChange, 0, len(entries))
	for i, entry := range entries {
		decodeMateChange(entry, i, state)
	}
}

func decodeMateFact[T any](state *MateState, fields map[string]json.RawMessage, name string, dest *T, required, nullable bool) {
	if err := decodePart(fields, name, dest, required, nullable); err != nil {
		state.unread[name] = err
	}
}

func decodePart[T any](fields map[string]json.RawMessage, name string, dest *T, required, nullable bool) error {
	raw, ok := fields[name]
	if !ok {
		if required {
			return fmt.Errorf("mate.%s is missing", name)
		}
		return nil
	}
	if !nullable && jsonNull(raw) {
		return fmt.Errorf("mate.%s must not be null", name)
	}
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("decode mate.%s: %w", name, err)
	}
	*dest = value
	return nil
}

func jsonNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func decodeMateChange(raw json.RawMessage, index int, state *MateState) {
	var change MateChange
	err := json.Unmarshal(raw, &change)
	if err == nil && !jsonNull(raw) {
		state.facts.Changes = append(state.facts.Changes, change)
		return
	}
	if err == nil {
		err = errors.New("must be an object")
	}
	entry := unreadChange{repos: change.RepoNames(), branch: change.Branch, number: change.Number}
	in := strings.Join(entry.repos, "+")
	switch {
	case in != "" && entry.number > 0:
		entry.err = fmt.Errorf("%s change #%d was not read: %w", in, entry.number, err)
	case entry.number > 0:
		entry.err = fmt.Errorf("change #%d was not read: %w", entry.number, err)
	case entry.branch != "":
		entry.err = fmt.Errorf("the change on branch %s was not read: %w", entry.branch, err)
	default:
		entry.err = fmt.Errorf("change entry %d was not read: %w", index+1, err)
	}
	state.unreadChanges = append(state.unreadChanges, entry)
}

// LockMateState waits until no supervisor holds path and keeps it until release.
// The descriptor is close-on-exec, so the server cannot inherit the lock.
func LockMateState(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mate state lock: create directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("mate state lock: open: %w", err)
	}
	if err := lockMateState(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("mate state lock: take: %w", err)
	}
	return func() { _ = f.Close() }, nil
}
