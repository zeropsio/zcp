package hq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/zeropsio/zcp/internal/runtime"
)

// ErrMateStateAbsent means the server has not written a state file here.
var ErrMateStateAbsent = errors.New("the Mate server has not written its state")

// The state file's link values.
const (
	MateLinkLinked    = "linked"
	MateLinkNotLinked = "not-linked"
)

// ErrMateStateUnheard means the server has not yet heard a state from HQ.
var ErrMateStateUnheard = errors.New("the Mate server has not heard its state from HQ")

// MateStateSource is the server's last state and current link standing.
// A watch signals replacement; callers read again after each signal.
type MateStateSource interface {
	Read() MateRead
	Watch(context.Context) (<-chan struct{}, error)
}

// MateStatePath is the file the server replaces on each link state.
func MateStatePath() string {
	return filepath.Join(runtime.HomeDir(), ".zcp", "hq", "state.json")
}

// MateStateLockPath is held by the supervisor for the server's lifetime.
func MateStateLockPath() string { return filepath.Join(filepath.Dir(MateStatePath()), "state.lock") }

type fileMateStateSource struct {
	path, projectID string
}

// NewFileMateStateSource reads the file written for projectID.
func NewFileMateStateSource(path, projectID string) MateStateSource {
	return fileMateStateSource{path: path, projectID: projectID}
}

func (s fileMateStateSource) Watch(ctx context.Context) (<-chan struct{}, error) {
	return WatchReplacedFile(ctx, s.path)
}

func (s fileMateStateSource) Read() MateRead {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return MateRead{}
	}
	if err != nil {
		return MateRead{Kind: MateUnreadable, Cause: fmt.Errorf("read state file: %w", err)}
	}
	doc, err := decodeMateState(raw, s.projectID)
	if err != nil {
		return MateRead{Kind: MateUnreadable, Cause: err}
	}
	held, err := stateLockHeld(filepath.Join(filepath.Dir(s.path), "state.lock"))
	if err != nil {
		return MateRead{Kind: MateUnreadable, Cause: fmt.Errorf("read the Mate server's lock: %w", err)}
	}
	if !held {
		doc.Link, doc.Reason = MateLinkNotLinked, "no_server"
	}
	return doc
}

func decodeMateState(raw []byte, projectID string) (MateRead, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return MateRead{}, fmt.Errorf("decode document: %w", err)
	}
	var doc MateRead
	if err := json.Unmarshal(fields["link"], &doc.Link); err != nil || (doc.Link != MateLinkLinked && doc.Link != MateLinkNotLinked) {
		return MateRead{}, errors.New("link must be linked or not-linked")
	}
	if reason, ok := fields["reason"]; ok {
		if err := json.Unmarshal(reason, &doc.Reason); err != nil || jsonNull(reason) {
			return MateRead{}, errors.New("reason must be a string")
		}
	}
	if heardAt, ok := fields["heardAt"]; ok {
		if err := json.Unmarshal(heardAt, &doc.HeardAt); err != nil {
			return MateRead{}, errors.New("heardAt must be a string or null")
		}
	}
	mateRaw, ok := fields["mate"]
	if !ok {
		return MateRead{}, errors.New("mate is missing")
	}
	if jsonNull(mateRaw) {
		doc.Kind = MateUnheard
		return doc, nil
	}
	var required map[string]json.RawMessage
	if err := json.Unmarshal(mateRaw, &required); err != nil || required == nil {
		return MateRead{}, errors.New("mate must be an object or null")
	}
	var state MateState
	if err := decodePart(required, "rev", &state.Rev, true, false); err != nil {
		return MateRead{}, err
	}
	if err := decodePart(required, "projectId", &state.ProjectID, true, false); err != nil {
		return MateRead{}, err
	}
	if err := decodePart(required, "chief", &state.Chief, true, true); err != nil {
		return MateRead{}, err
	}
	if state.Rev < 0 {
		return MateRead{}, errors.New("mate.rev must not be negative")
	}
	if state.ProjectID == "" || (projectID != "" && state.ProjectID != projectID) {
		return MateRead{}, errors.New("mate.projectId does not name this project")
	}
	if state.Chief != nil && state.Chief.ProjectID == "" {
		return MateRead{}, errors.New("mate.chief.projectId must be a project ID")
	}
	decodeMateFacts(required, &state)
	read := HeardMateRead(state, doc.Link)
	read.Reason, read.HeardAt = doc.Reason, doc.HeardAt
	return read, nil
}

func decodeMateFacts(fields map[string]json.RawMessage, state *MateState) {
	state.unread = make(map[string]error)
	decodeMateFact(state, fields, "appId", &state.AppID, true, true)
	decodeMateFact(state, fields, "repos", &state.Repos, true, false)
	decodeMateFact(state, fields, "inventoryBranches", &state.InventoryBranches, false, true)
	decodeMateFact(state, fields, "startCandidates", &state.StartCandidates, false, true)
	decodeMateFact(state, fields, "newWorkStart", &state.NewWorkStart, false, true)
	decodeMateFact(state, fields, "previewBuilds", &state.PreviewBuilds, false, true)
	decodeMateFact(state, fields, "problems", &state.Problems, false, true)
	decodeMateFact(state, fields, "mergeLimited", &state.MergeLimited, false, false)
	decodeMateFact(state, fields, "name", &state.Name, false, true)
	decodeMateFact(state, fields, "face", &state.Face, false, true)
	decodeMateFact(state, fields, "standupRequestedBy", &state.StandupRequestedBy, false, true)
	decodeMateFact(state, fields, "appName", &state.AppName, false, true)
	decodeMateFact(state, fields, "production", &state.Production, false, true)
	decodeMateFact(state, fields, "hasStage", &state.HasStage, false, true)
	decodeMateFact(state, fields, "mates", &state.Mates, false, true)

	var entries []json.RawMessage
	decodeMateFact(state, fields, "changes", &entries, true, false)
	state.Changes = make([]MateChange, 0, len(entries))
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
		state.Changes = append(state.Changes, change)
		return
	}
	if err == nil {
		err = errors.New("must be an object")
	}
	entry := unreadChange{repo: change.Repo, branch: change.Branch, number: change.Number}
	switch {
	case entry.repo != "" && entry.number > 0:
		entry.err = fmt.Errorf("%s change #%d was not read: %w", entry.repo, entry.number, err)
	case entry.repo != "" && entry.branch != "":
		entry.err = fmt.Errorf("%s branch %s change was not read: %w", entry.repo, entry.branch, err)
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

func stateLockHeld(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open: %w", err)
	}
	defer f.Close()
	return probeMateStateLock(f)
}
