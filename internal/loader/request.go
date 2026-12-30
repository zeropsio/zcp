package loader

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Request kinds (C4).
const (
	KindUpdate       = "update"
	KindRestart      = "restart"
	KindDev          = "dev"
	KindPin          = "pin"
	KindPinEnd       = "pin-end"
	KindHoldLocal    = "hold-local"
	KindReleaseLocal = "release-local"
	KindOff          = "off"
	KindOn           = "on"
	KindWake         = "wake"
)

// Components the loader places.
const (
	ComponentMate = "mate"
	ComponentZCP  = "zcp"
)

// Bounds of the bounded requests (row B4, C4).
const (
	PinDefault   = 24 * time.Hour
	PinMax       = 7 * 24 * time.Hour
	HoldLocalMax = 30 * time.Minute
)

// Request is one inbox file (C4, loader design rev 7). Targets name each component the request moves, by
// bare version: "" is the newest offered when the update starts, an absent component is left as it is.
type Request struct {
	ID        string              `json:"id"`
	Kind      string              `json:"kind"`
	Targets   map[string]string   `json:"targets,omitempty"`
	Artifacts map[string]Artifact `json:"artifacts,omitempty"`
	Reason    string              `json:"reason,omitempty"`
	Until     string              `json:"until,omitempty"`
}

// Artifact is a dev build of one component (C4 dev): a file the loader can read and the version it is.
type Artifact struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// BareVersion drops a leading v of a release version (v9.427.0 is 9.427.0): the wire carries bare ones.
func BareVersion(v string) string {
	if len(v) > 1 && (v[0] == 'v' || v[0] == 'V') && v[1] >= '0' && v[1] <= '9' {
		return v[1:]
	}
	return v
}

// NewID is a request id: a random UUID (version 4).
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("request id: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Update asks for targets; a person's Update carries the browser's request id.
func Update(id string, targets map[string]string) (Request, error) {
	if len(targets) == 0 {
		return Request{}, errors.New("update: name at least one component")
	}
	bare := make(map[string]string, len(targets))
	for c, v := range targets {
		if c != ComponentMate && c != ComponentZCP {
			return Request{}, fmt.Errorf("update: unknown component %q", c)
		}
		bare[c] = BareVersion(v)
	}
	return Request{ID: id, Kind: KindUpdate, Targets: bare}, nil
}

// Restart asks for a handover onto the committed Mate.
func Restart(id string) Request { return Request{ID: id, Kind: KindRestart} }

// Pin keeps dev builds for reason until now+for; zero for is the default, more than the maximum is refused.
func Pin(id, reason string, now time.Time, d time.Duration) (Request, error) {
	if strings.TrimSpace(reason) == "" {
		return Request{}, errors.New("pin: a reason is required")
	}
	if d == 0 {
		d = PinDefault
	}
	if d < 0 || d > PinMax {
		return Request{}, fmt.Errorf("pin: %s is outside (0, %s]", d, PinMax)
	}
	return Request{ID: id, Kind: KindPin, Reason: reason, Until: now.Add(d).UTC().Format(time.RFC3339)}, nil
}

// PinEnd returns to the newest release on the next run.
func PinEnd(id string) Request { return Request{ID: id, Kind: KindPinEnd} }

// Dev places dev builds: each artifact names a file the loader can read and its version. The writer keeps
// the file until the request's receipt is done (C4).
func Dev(id string, artifacts map[string]Artifact) (Request, error) {
	if len(artifacts) == 0 {
		return Request{}, errors.New("dev: name a build")
	}
	for c, a := range artifacts {
		if (c != ComponentMate && c != ComponentZCP) || !filepath.IsAbs(a.Path) {
			return Request{}, fmt.Errorf("dev: %s needs an absolute path, got %q", c, a.Path)
		}
		if a.Version == "" {
			return Request{}, fmt.Errorf("dev: %s %s names no version", c, a.Path)
		}
	}
	return Request{ID: id, Kind: KindDev, Artifacts: artifacts}, nil
}

// Off turns the Mate off: the loader stops its server and keeps it stopped until On (state.json enabled false).
func Off(id string) Request { return Request{ID: id, Kind: KindOff} }

// On turns an off Mate on again.
func On(id string) Request { return Request{ID: id, Kind: KindOn} }

// HoldLocal leaves the server stopped on every wake until now+for, at most HoldLocalMax. The loader
// stops nothing for a hold without a reason, so a blank one is refused.
func HoldLocal(id, reason string, now time.Time, d time.Duration) (Request, error) {
	if strings.TrimSpace(reason) == "" {
		return Request{}, errors.New("hold-local: a reason is required")
	}
	if d <= 0 || d > HoldLocalMax {
		return Request{}, fmt.Errorf("hold-local: %s is outside (0, %s]", d, HoldLocalMax)
	}
	return Request{ID: id, Kind: KindHoldLocal, Reason: reason, Until: now.Add(d).UTC().Format(time.RFC3339)}, nil
}

// ReleaseLocal ends a hold-local.
func ReleaseLocal(id string) Request { return Request{ID: id, Kind: KindReleaseLocal} }

// requestPath is the inbox file of id.
func (s Store) requestPath(id string) string { return filepath.Join(s.InboxPath(), id+".json") }

// Submit writes the request into the inbox, temp then rename, so the loader reads it whole or not at all.
// The rename, with the inbox directory synced, is acceptance (C4): the request is durable, and a retry
// with the same id finds it.
func (s Store) Submit(r Request) error {
	if r.ID == "" || strings.ContainsAny(r.ID, "/.") {
		return fmt.Errorf("submit: invalid request id %q", r.ID)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("submit %s: %w", r.ID, err)
	}
	tmp, err := os.CreateTemp(s.InboxPath(), "."+r.ID+"-*.tmp")
	if err != nil {
		return fmt.Errorf("submit %s: %w", r.ID, err)
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(body)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("submit %s: %w", r.ID, err)
	}
	// The loader runs as root and reads it; 0644 lets a later reader of the inbox see what was asked.
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return fmt.Errorf("submit %s: %w", r.ID, err)
	}
	if err := os.Rename(tmp.Name(), s.requestPath(r.ID)); err != nil {
		return fmt.Errorf("submit %s: %w", r.ID, err)
	}
	return syncDir(s.InboxPath())
}

// syncDir makes a rename in dir durable. The inbox is 1733 (others write, never list), so a writer that
// is not root may not open it: the rename has landed, the request is accepted, and the loader, which
// reads the inbox as root, makes it durable when it takes it.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if errors.Is(err, fs.ErrPermission) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}

// Exit codes of a waited request, as the updater's --wait answered them.
const (
	ExitCommitted = 0
	ExitFailed    = 1
	ExitUndecided = 3
)

// Verdict is the answer to a waited request id from the projection: done says the receipt is settled.
// Every component committed is 0, any failed is 1, anything else (not received, not done, a component
// left waiting) is 3, each with its line.
func Verdict(st State, id string) (code int, line string, done bool) {
	r, ok := st.Receipt(id)
	if !ok {
		return ExitUndecided, "waiting: the loader has not answered request " + id, false
	}
	var failed, waiting, committed, held []string
	for _, c := range sortedKeys(r.Outcomes) {
		o := r.Outcomes[c]
		desc := strings.TrimSpace(c + " " + o.Version)
		if o.Why != "" {
			desc += ": " + o.Why
		}
		switch o.State {
		case OutcomeFailed:
			failed = append(failed, desc)
		case OutcomeCommitted:
			if r.Kind == KindHoldLocal {
				// the hold expired or was released: the server is not held stopped
				failed = append(failed, desc)
				continue
			}
			committed = append(committed, desc)
		case OutcomeHeld:
			held = append(held, joinOr(nonEmpty(o.Why), desc))
		default:
			waiting = append(waiting, desc)
		}
	}
	switch {
	case !r.Done:
		return ExitUndecided, "waiting: " + joinOr(waiting, "request "+id+" is in progress"), false
	case len(failed) > 0:
		return ExitFailed, "failed: " + strings.Join(failed, "; "), true
	case len(waiting) > 0:
		return ExitUndecided, "waiting: " + strings.Join(waiting, "; "), true
	case len(held) > 0:
		return ExitCommitted, "held: " + strings.Join(held, "; "), true
	}
	return ExitCommitted, "committed: " + joinOr(committed, r.Kind), true
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func sortedKeys(m map[string]Outcome) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func joinOr(parts []string, empty string) string {
	if len(parts) == 0 {
		return empty
	}
	return strings.Join(parts, "; ")
}
