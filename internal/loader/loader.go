// Package loader is zcp's side of the release loader's files in a Mate container (zeropsio/mate-loader;
// the contract is the loader design's section 21, C1, C2, C4 and C10): the public projection the loader
// writes (state.json), the inbox zcp writes requests into, and the wake. zcp never writes the loader's
// record; it reads the projection and asks by request.
package loader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Dir is the loader's store, root-owned (C1).
const Dir = "/var/lib/mate-loader"

// Files and units zcp reads or names (C1, C5, C10).
const (
	// StateFile is the public projection, the one file every reader uses.
	StateFile = "state.json"
	// InboxDir takes requests (C4); a .path unit wakes the loader when it is not empty.
	InboxDir = "inbox"
	// ImportFile is the crossing's hand-off, folded into the record by the loader's first run (C10).
	ImportFile = "import.json"
	// ZCPReleaseMark exists while /usr/local/bin/zcp is the committed zcp: zcp-work's hold lifts on it.
	ZCPReleaseMark = "/run/mate-loader/zcp-release"
	// WakeUnit is every event's way into a loader run (section 3).
	WakeUnit = "mate-loader-wake.service"
	// ZCPLink is the committed zcp agents and units run.
	ZCPLink = "/usr/local/bin/zcp"
	// MateCurrent links the committed Mate's directory.
	MateCurrent = "mate-current"
)

// Store is the loader's directory; Dir in a container.
type Store struct{ Dir string }

// Container is the store of a Mate container.
func Container() Store { return Store{Dir: Dir} }

// StatePath is state.json.
func (s Store) StatePath() string { return filepath.Join(s.Dir, StateFile) }

// InboxPath is the request inbox.
func (s Store) InboxPath() string { return filepath.Join(s.Dir, InboxDir) }

// ImportPath is the crossing's hand-off.
func (s Store) ImportPath() string { return filepath.Join(s.Dir, ImportFile) }

// MateCurrentPath is the committed Mate's link.
func (s Store) MateCurrentPath() string { return filepath.Join(s.Dir, MateCurrent) }

// StateSchema is the projection's schema zcp reads (C2).
const StateSchema = 1

// Phases of the loader's record (section 3).
const (
	PhaseIdle       = "idle"
	PhaseStarting   = "starting"
	PhaseExiting    = "exiting"
	PhaseGo         = "go"
	PhaseCommitting = "committing"
)

// Outcome states of a receipt (C2).
const (
	OutcomeCommitted = "committed"
	OutcomeFailed    = "failed"
	OutcomeWaiting   = "waiting"
	// OutcomeHeld is a hold-local done: the run stopped the server and keeps it stopped.
	OutcomeHeld = "held"
)

// Committed is one component's committed version.
type Committed struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// Outcome is a receipt's answer for one component.
type Outcome struct {
	State   string `json:"state"`
	Why     string `json:"why,omitempty"`
	Version string `json:"version,omitempty"`
	At      string `json:"at,omitempty"`
}

// Receipt is one request with the loader's answer, by its id (C2 "requests").
type Receipt struct {
	ID       string             `json:"id"`
	Kind     string             `json:"kind"`
	Targets  []string           `json:"targets"`
	At       string             `json:"at"`
	Done     bool               `json:"done"`
	Outcomes map[string]Outcome `json:"outcome"`
}

// State is state.json, the public projection (C2), as the loader's run writes it.
type State struct {
	Schema        int                  `json:"schema"`
	Phase         string               `json:"phase"`
	Committed     map[string]Committed `json:"committed"`
	ZCPGeneration int64                `json:"zcpGeneration"`
	Available     map[string]string    `json:"available,omitempty"`
	// Policy is hold, auto, pool or unknown: the organisation's policy as HQ last answered it.
	Policy       string              `json:"policy"`
	LastAsk      string              `json:"lastAsk,omitempty"`
	LastAskError string              `json:"lastAskError,omitempty"`
	LastDiscover string              `json:"lastDiscovery,omitempty"`
	Waiting      map[string]string   `json:"waiting,omitempty"`
	Receipts     []Receipt           `json:"requests"` // newest last
	Capabilities map[string][]string `json:"capabilities,omitempty"`
	Pin          *PinState           `json:"pin"`
}

// PinState is a pin the loader holds (C2): no automatic update until Until.
type PinState struct {
	Reason string `json:"reason"`
	Until  string `json:"until"`
}

// Receipt finds the receipt of request id.
func (st State) Receipt(id string) (Receipt, bool) {
	for _, r := range st.Receipts {
		if r.ID == id {
			return r, true
		}
	}
	return Receipt{}, false
}

// ErrNotCrossed is a container the loader does not own yet: state.json is absent and the old updater
// still owns zcp and the Mate (C2).
var ErrNotCrossed = errors.New("the release loader does not own this container yet")

// ReadState reads state.json. Absent is ErrNotCrossed; a file that does not read, does not decode or
// names another schema is an error, never "nothing committed".
func (s Store) ReadState() (State, error) {
	raw, err := os.ReadFile(s.StatePath())
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNotCrossed
	}
	if err != nil {
		return State{}, fmt.Errorf("read loader state: %w", err)
	}
	return decodeState(raw)
}

func decodeState(raw []byte) (State, error) {
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return State{}, fmt.Errorf("read loader state: %w", err)
	}
	if st.Schema != StateSchema {
		return State{}, fmt.Errorf("read loader state: schema %d, this zcp reads %d", st.Schema, StateSchema)
	}
	return st, nil
}

// Crossed says the loader owns this container: state.json exists, whether or not it reads.
func (s Store) Crossed() bool {
	_, err := os.Lstat(s.StatePath())
	return err == nil
}

// Wake starts a loader run without waiting for it: the wake service counts the event, so a run already
// working starts again after it (section 3, C10).
func Wake(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", "start", "--no-block", WakeUnit)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("wake the loader: %w: %s", err, out)
	}
	return nil
}

// MateContract reads the zcp-Mate contract number staged Mate version v declares in its package
// (C11: versions/mate/<v>/package/package.json, field mate.contract).
func (s Store) MateContract(v string) (int, error) {
	path := filepath.Join(s.Dir, "versions", ComponentMate, v, "package", "package.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("mate contract: %w", err)
	}
	var pkg struct {
		Mate struct {
			Contract int `json:"contract"`
		} `json:"mate"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return 0, fmt.Errorf("mate contract: %s: %w", path, err)
	}
	if pkg.Mate.Contract == 0 {
		return 0, fmt.Errorf("mate contract: %s declares none", path)
	}
	return pkg.Mate.Contract, nil
}
